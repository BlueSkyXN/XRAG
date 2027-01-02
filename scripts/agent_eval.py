#!/usr/bin/env python3
"""XRAG 独立 Agent 对照评测框架 (C4 / R13 / T13)。

实现 SPEC §7.3 的 A–F 六组对照、严格信息隔离、显式预算控制与五类失败归因：
- `not_found`（查不到）
- `found_not_read`（找到了但没读）
- `read_wrong_judgment`（读过却判断错）
- `citation_error`（引用错）
- `count_error`（计数错）

支持两种执行模式：
1. 离线确定性基线模式：在固定合成语料上使用受控策略调用真实本地 `rg`/文件工具或本地 `xrag-server` MCP，零收费 API 调用、100% 可复现。
2. 可插拔真实模型 / 外部 Agent 适配钩子：支持挂载外部命令或 Python 回调；未执行真实模型/付费试跑时显式单列缺口，不填零。
"""
from __future__ import annotations

import argparse
from dataclasses import asdict, dataclass, field
import hashlib
import json
from pathlib import Path
import platform
import random
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from typing import Any, Callable

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import route_eval as reval

ROOT = SCRIPT_DIR.parent
AGENT_CASES_PATH = ROOT / 'examples/route-eval/agent_cases.json'
SKILL_PATH = ROOT / 'skills/xrag-retrieval/SKILL.md'
HARNESS_REVISION = '2026-12-31.c4.21'

FAILURE_CATEGORIES = (
    'not_found',
    'found_not_read',
    'read_wrong_judgment',
    'citation_error',
    'count_error',
)

STAGE_CATEGORIES = (
    'scope',
    'routing',
    'recall',
    'ranking',
    'readback',
    'reasoning',
    'counting',
)

FORBIDDEN_EXECUTOR_KEYS = frozenset({
    'rubric',
    'ideal_plan',
    'plan',
    'expected',
    'expected_verdict',
    'acceptable_verdicts',
    'expected_answer',
    'expected_answer_terms',
    'forbidden_answer_terms',
    'expected_citations',
    'allowed_extra_citations',
    'require_all_citations',
    'expected_count',
    'search_scope',
    'expected_entities',
    'excluded_entities',
    'required_evidence',
    'recurrence_by_entity',
    'required_version_tag',
    'require_explicit_read',
    'requires_version_history',
    'answer_files',
    'answer_entities',
    'eval_split',
    'leakage_group',
    'category',
    'ground_truth',
    'forbidden_in_distractors',
    'grade',
    'attribution',
})

FORBIDDEN_PAYLOAD_MARKERS = (
    'agent_cases.json',
    'suite.json',
    'route_eval.py',
    'agent_eval.py',
)

MAIN_BASELINE_MCP_INSTRUCTIONS = (
    'Use tools for actions. Research returns a durable XRAG job; disconnecting '
    'does not cancel it. Resources and prompts contain usage guidance, not extra privileges.'
)


# ---------- control group specs (SPEC §7.3) ----------

@dataclass(frozen=True)
class ControlGroupSpec:
    group_id: str
    label: str
    surface_kind: str  # 'fs_rg' | 'mcp'
    mcp_profile: str | None  # None | 'main_baseline' | 'pr19' | 'phase_a' | 'c3_scheduled'
    skill_enabled: bool
    supports_version_history: bool
    c3_scheduling: bool
    purpose: str
    default_enabled_pre_c3: bool = True


CONTROL_GROUPS: dict[str, ControlGroupSpec] = {
    'A': ControlGroupSpec(
        group_id='A',
        label='A · 目录 / rg / 原文读取',
        surface_kind='fs_rg',
        mcp_profile=None,
        skill_enabled=False,
        supports_version_history=False,
        c3_scheduling=False,
        purpose='判断 XRAG 对现有工作方式的增益',
    ),
    'B': ControlGroupSpec(
        group_id='B',
        label='B · 主线 MCP (main 基线)',
        surface_kind='mcp',
        mcp_profile='main_baseline',
        skill_enabled=False,
        supports_version_history=True,
        c3_scheduling=False,
        purpose='产品基线',
    ),
    'C': ControlGroupSpec(
        group_id='C',
        label='C · #19 MCP',
        surface_kind='mcp',
        mcp_profile='pr19',
        skill_enabled=False,
        supports_version_history=True,
        c3_scheduling=False,
        purpose='接口说明和查询控制的合并效果',
    ),
    'D': ControlGroupSpec(
        group_id='D',
        label='D · #19 MCP + 检索 Skill',
        surface_kind='mcp',
        mcp_profile='pr19',
        skill_enabled=True,
        supports_version_history=True,
        c3_scheduling=False,
        purpose='单独判断使用指导的增益',
    ),
    'E': ControlGroupSpec(
        group_id='E',
        label='E · 正确性修订后实现 (schedule OFF)',
        surface_kind='mcp',
        mcp_profile='phase_a',
        skill_enabled=False,
        supports_version_history=True,
        c3_scheduling=False,
        purpose='分离底层正确性改动',
    ),
    'F': ControlGroupSpec(
        group_id='F',
        label='F · 正确性修订 + C3 有界调度 (schedule=true)',
        surface_kind='mcp',
        mcp_profile='c3_scheduled',
        skill_enabled=False,
        supports_version_history=True,
        c3_scheduling=True,
        purpose='分离自动选路收益',
        default_enabled_pre_c3=False,
    ),
}

GROUP_ORDER = ('A', 'B', 'C', 'D', 'E', 'F')


# ---------- errors & budget ----------

class IsolationViolationError(RuntimeError):
    """Raised whenever grader-side rubric/ground-truth data leaks into executor payload."""


class BudgetExceededError(RuntimeError):
    """Raised when a task execution reaches an explicit budget limit."""

    def __init__(self, dimension: str, limit: Any, current: Any):
        self.dimension = dimension
        self.limit = limit
        self.current = current
        super().__init__(f'budget exceeded on {dimension}: current={current}, limit={limit}')


@dataclass(frozen=True)
class BudgetConfig:
    max_steps: int = 8
    max_tool_calls: int = 10
    max_read_chars: int = 24000
    max_latency_ms: float = 30000.0
    max_tokens: int | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            'max_steps': self.max_steps,
            'max_tool_calls': self.max_tool_calls,
            'max_read_chars': self.max_read_chars,
            'max_latency_ms': self.max_latency_ms,
            'max_tokens': self.max_tokens,
        }


class BudgetTracker:
    """Enforces explicit per-task step, tool-call, read-character, latency, and token budgets."""

    def __init__(self, config: BudgetConfig):
        self.config = config
        self.steps = 0
        self.tool_calls = 0
        self.read_chars = 0
        self.explicit_read_chars = 0
        self.response_chars = 0
        self.latency_ms = 0.0
        self.model_calls = 0
        self.embedding_requests = 0
        self.rerank_requests = 0
        self.tool_errors = 0
        self.tokens_used: int | None = None
        self.input_tokens: int | None = None
        self.output_tokens: int | None = None
        self.reported_cost_usd: float | None = None
        self.budget_exceeded = False
        self.exceeded_dimension: str | None = None

    def check_before_call(self, *, new_step: bool = True) -> None:
        if self.budget_exceeded:
            raise BudgetExceededError(self.exceeded_dimension or 'budget', None, None)
        if self.tool_calls >= self.config.max_tool_calls:
            self._trip('max_tool_calls', self.config.max_tool_calls, self.tool_calls)
        next_steps = self.steps + (1 if new_step else 0)
        if next_steps > self.config.max_steps:
            self._trip('max_steps', self.config.max_steps, next_steps)
        if self.read_chars >= self.config.max_read_chars:
            self._trip('max_read_chars', self.config.max_read_chars, self.read_chars)
        if self.latency_ms >= self.config.max_latency_ms:
            self._trip('max_latency_ms', self.config.max_latency_ms, round(self.latency_ms, 2))
        if self.config.max_tokens is not None and self.tokens_used is not None and self.tokens_used >= self.config.max_tokens:
            self._trip('max_tokens', self.config.max_tokens, self.tokens_used)

    def remaining_read_chars(self) -> int:
        return max(0, self.config.max_read_chars - self.read_chars)

    def record_call(
        self,
        *,
        ms: float,
        response_chars: int,
        read_chars: int,
        explicit_read_chars: int,
        embedding_requests: int = 0,
        rerank_requests: int = 0,
        ok: bool = True,
        new_step: bool = True,
        truncated_by_budget: bool = False,
    ) -> None:
        self.tool_calls += 1
        if new_step:
            self.steps += 1
        self.latency_ms += max(0.0, float(ms))
        self.response_chars += max(0, int(response_chars))
        self.read_chars += max(0, int(read_chars))
        self.explicit_read_chars += max(0, int(explicit_read_chars))
        self.embedding_requests += max(0, int(embedding_requests))
        self.rerank_requests += max(0, int(rerank_requests))
        self.model_calls += max(0, int(embedding_requests)) + max(0, int(rerank_requests))
        if not ok:
            self.tool_errors += 1
        if truncated_by_budget or self.read_chars > self.config.max_read_chars:
            self.budget_exceeded = True
            self.exceeded_dimension = self.exceeded_dimension or 'max_read_chars'
        if self.latency_ms > self.config.max_latency_ms:
            self.budget_exceeded = True
            self.exceeded_dimension = self.exceeded_dimension or 'max_latency_ms'

    def record_llm_usage(self, usage: dict[str, Any] | None) -> None:
        if not usage:
            return
        incoming = usage.get('input_tokens', usage.get('prompt_tokens'))
        outgoing = usage.get('output_tokens', usage.get('completion_tokens'))
        if incoming is not None:
            self.input_tokens = (self.input_tokens or 0) + int(incoming)
        if outgoing is not None:
            self.output_tokens = (self.output_tokens or 0) + int(outgoing)
        if usage.get('cost_usd') is not None:
            self.reported_cost_usd = (self.reported_cost_usd or 0) + float(usage['cost_usd'])
        total = usage.get('total_tokens')
        if total is None and incoming is not None and outgoing is not None:
            total = int(incoming) + int(outgoing)
        if total is not None:
            self.tokens_used = (self.tokens_used or 0) + int(total)
            if self.config.max_tokens is not None and self.tokens_used > self.config.max_tokens:
                self.budget_exceeded = True
                self.exceeded_dimension = self.exceeded_dimension or 'max_tokens'

    def _trip(self, dimension: str, limit: Any, current: Any) -> None:
        self.budget_exceeded = True
        self.exceeded_dimension = dimension
        raise BudgetExceededError(dimension, limit, current)

    def snapshot(self) -> dict[str, Any]:
        return {
            'steps': self.steps,
            'tool_calls': self.tool_calls,
            'read_chars': self.read_chars,
            'explicit_read_chars': self.explicit_read_chars,
            'response_chars': self.response_chars,
            'latency_ms': round(self.latency_ms, 2),
            'model_calls': self.model_calls,
            'embedding_requests': self.embedding_requests,
            'rerank_requests': self.rerank_requests,
            'tool_errors': self.tool_errors,
            'error_rate': round(self.tool_errors / self.tool_calls, 4) if self.tool_calls else 0.0,
            'tokens_used': self.tokens_used,
            'input_tokens': self.input_tokens,
            'output_tokens': self.output_tokens,
            'reported_cost_usd': self.reported_cost_usd,
            'budget_exceeded': self.budget_exceeded,
            'exceeded_dimension': self.exceeded_dimension,
        }


# ---------- isolation boundary ----------

def _scan_forbidden_keys(obj: Any, path: str = '$') -> list[str]:
    hits: list[str] = []
    if isinstance(obj, dict):
        for k, v in obj.items():
            kl = str(k).lower()
            if kl in FORBIDDEN_EXECUTOR_KEYS:
                hits.append(f'{path}.{k}')
            hits.extend(_scan_forbidden_keys(v, f'{path}.{k}'))
    elif isinstance(obj, list):
        for i, item in enumerate(obj):
            hits.extend(_scan_forbidden_keys(item, f'{path}[{i}]'))
    return hits


def assert_no_rubric_leakage(payload: dict[str, Any], rubric: dict[str, Any] | None = None) -> dict[str, Any]:
    """Verify executor payload has zero grader-side rubric, ideal plan, or ground-truth leakage."""
    bad_keys = _scan_forbidden_keys(payload)
    if bad_keys:
        raise IsolationViolationError(f'forbidden rubric keys present in executor payload: {bad_keys}')
    serialized = json.dumps(payload, ensure_ascii=False, sort_keys=True)
    for marker in FORBIDDEN_PAYLOAD_MARKERS:
        if marker in serialized:
            raise IsolationViolationError(f'forbidden eval asset marker leaked into executor payload: {marker}')

    # Verify non-question fields never contain rubric ideal_plan steps or exact rubric anchors.
    if rubric:
        non_question = {k: v for k, v in payload.items() if k != 'task'}
        task_copy = dict(payload.get('task') or {})
        task_copy.pop('question', None)
        non_question['task_meta'] = task_copy
        nq_text = json.dumps(non_question, ensure_ascii=False)
        for step in (rubric.get('ideal_plan') or {}).get('steps', []):
            if step and step in nq_text:
                raise IsolationViolationError(f'ideal_plan step leaked into executor payload: {step}')
        for ev in rubric.get('required_evidence') or []:
            anchor = ev.get('anchor', '')
            if len(anchor) >= 8 and anchor in nq_text:
                raise IsolationViolationError(f'rubric anchor leaked into executor payload: {anchor}')

    digest = hashlib.sha256(serialized.encode('utf-8')).hexdigest()
    return {'passed': True, 'payload_sha256': digest}


def build_executor_payload(
    raw_case: dict[str, Any],
    group: ControlGroupSpec,
    tool_schemas: list[dict[str, Any]],
    budget: BudgetConfig,
    *,
    runtime_version_context: dict[str, Any] | None = None,
    instructions: str = '',
    guidance_text: str | None = None,
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Build strictly isolated executor payload containing ONLY public task & user-facing tool surface."""
    pub = raw_case.get('public')
    if not isinstance(pub, dict):
        raise ValueError(f'case missing public section: {raw_case}')
    allowed_public_keys = ('id', 'question', 'kbs', 'version_context')
    extra_public = set(pub) - set(allowed_public_keys)
    if extra_public:
        raise IsolationViolationError(f'unexpected fields in public task section: {sorted(extra_public)}')
    vctx = dict(pub.get('version_context') or {})
    if runtime_version_context:
        for k in ('saved_ref', 'saved_handle', 'phase', 'version_mode'):
            if k in runtime_version_context and runtime_version_context[k] is not None:
                vctx[k] = runtime_version_context[k]
    payload: dict[str, Any] = {
        'task': {
            'id': str(pub['id']),
            'question': str(pub['question']),
            'kbs': list(pub.get('kbs') or []),
            'version_context': vctx,
        },
        'group': {
            'id': group.group_id,
            'surface_kind': group.surface_kind,
            'skill_enabled': group.skill_enabled,
            'c3_scheduling': group.c3_scheduling,
        },
        'instructions': instructions,
        'guidance': guidance_text if group.skill_enabled else None,
        'tools': json.loads(json.dumps(tool_schemas, ensure_ascii=False)),
        'budget': budget.to_dict(),
    }
    audit = assert_no_rubric_leakage(payload, raw_case.get('rubric'))
    return payload, audit


# ---------- tool trace & sandboxes ----------

@dataclass
class ToolCallRecord:
    seq: int
    step: int
    tool: str
    arguments: dict[str, Any]
    ok: bool
    error_code: str | None
    ms: float
    model_calls: int
    embedding_requests: int
    rerank_requests: int
    response_chars: int
    read_chars: int
    explicit_read_chars: int
    retrieved_paths: list[str] = field(default_factory=list)
    support_refs: list[str] = field(default_factory=list)
    read_entries: list[dict[str, Any]] = field(default_factory=list)
    chunk_entries: list[dict[str, Any]] = field(default_factory=list)
    total: dict[str, Any] | None = None
    coverage: dict[str, Any] | None = None
    handle: str | None = None
    next_cursor: str | None = None
    cache_complete: bool | None = None
    raw_meta: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


def _clip_text_to_budget(text: str, remaining: int) -> tuple[str, bool]:
    if remaining <= 0:
        return '', bool(text)
    if len(text) <= remaining:
        return text, False
    return text[:remaining], True


def _document_span(source: dict, text: str) -> tuple[int, int] | None:
    """仅记录实际交付、可按 next_offset 续读的文档起点和全文字符数。"""
    start, total, nxt = source.get('offset'), source.get('total_chars'), source.get('next_offset')
    if (source.get('kind') != 'document' or source.get('budget_truncated') or not text
            or type(start) is not int or type(total) is not int or source.get('length') != len(text)):
        return None
    end = start + len(text)
    if not 0 <= start < end <= total or (nxt is not None and type(nxt) is not int):
        return None
    if nxt != (end if end < total else None):
        return None
    if (start != 0 or end != total) and not source.get('ref'):
        return None
    return start, total


def fs_rg_tool_schemas() -> list[dict[str, Any]]:
    return [
        {
            'name': 'fs_list',
            'description': '列出语料目录内的文件（相对路径）。',
            'inputSchema': {
                'type': 'object',
                'properties': {
                    'prefix': {'type': 'string', 'description': '可选相对目录前缀'},
                },
                'additionalProperties': False,
            },
        },
        {
            'name': 'fs_rg',
            'description': '在语料目录内按正则或固定字符串搜索文本行（基于本地 rg）。',
            'inputSchema': {
                'type': 'object',
                'properties': {
                    'pattern': {'type': 'string'},
                    'fixed_strings': {'type': 'boolean'},
                    'word_regexp': {'type': 'boolean'},
                    'path': {'type': 'string'},
                    'max_results': {'type': 'integer', 'minimum': 1, 'maximum': 200},
                },
                'required': ['pattern'],
                'additionalProperties': False,
            },
        },
        {
            'name': 'fs_read',
            'description': '按相对路径读取语料文件的原文片段。',
            'inputSchema': {
                'type': 'object',
                'properties': {
                    'path': {'type': 'string'},
                    'line_start': {'type': 'integer', 'minimum': 1},
                    'line_end': {'type': 'integer', 'minimum': 1},
                    'offset': {'type': 'integer', 'minimum': 0},
                    'length': {'type': 'integer', 'minimum': 1},
                },
                'required': ['path'],
                'additionalProperties': False,
            },
        },
    ]


class ToolSandbox:
    """Base class for isolated group tool surfaces."""

    surface_kind: str = 'abstract'
    instructions: str = ''

    def __init__(self, budget: BudgetTracker):
        self.budget = budget
        self.trace: list[ToolCallRecord] = []
        self._seq = 0

    def tool_schemas(self) -> list[dict[str, Any]]:
        raise NotImplementedError

    def call(self, tool_name: str, arguments: dict[str, Any] | None = None, *, new_step: bool = True) -> dict[str, Any]:
        raise NotImplementedError


class FsRgSandbox(ToolSandbox):
    """Group A sandbox: directory listing, local rg search, raw file read. Zero XRAG MCP access."""

    surface_kind = 'fs_rg'
    instructions = '仅允许使用目录列举（fs_list）、rg 文本搜索（fs_rg）与原文读取（fs_read）完成任务。'

    def __init__(self, corpus_root: Path, budget: BudgetTracker, *, prefer_rg: bool = True):
        super().__init__(budget)
        self._root = corpus_root.resolve()
        self._rg_bin = shutil.which('rg') if prefer_rg else None
        self._schemas = fs_rg_tool_schemas()
        self._allowed = {t['name'] for t in self._schemas}

    def tool_schemas(self) -> list[dict[str, Any]]:
        return json.loads(json.dumps(self._schemas, ensure_ascii=False))

    def _safe_path(self, rel: str | None) -> Path | None:
        if not rel:
            return self._root
        p = Path(rel)
        if p.is_absolute():
            return None
        resolved = (self._root / p).resolve()
        try:
            resolved.relative_to(self._root)
        except ValueError:
            return None
        return resolved

    def call(self, tool_name: str, arguments: dict[str, Any] | None = None, *, new_step: bool = True) -> dict[str, Any]:
        args = dict(arguments or {})
        try:
            self.budget.check_before_call(new_step=new_step)
        except BudgetExceededError as exc:
            return {'ok': False, 'error': {'code': 'BUDGET_EXCEEDED', 'message': str(exc), 'dimension': exc.dimension}}

        self._seq += 1
        start = time.perf_counter()
        if tool_name not in self._allowed:
            ms = (time.perf_counter() - start) * 1000
            err = {'code': 'TOOL_UNAVAILABLE', 'message': f'tool not exposed in Group A fs_rg surface: {tool_name}'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                ok=False, error_code='TOOL_UNAVAILABLE', ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        if tool_name == 'fs_list':
            return self._run_list(args, start, new_step)
        if tool_name == 'fs_rg':
            return self._run_rg(args, start, new_step)
        return self._run_read(args, start, new_step)

    def _run_list(self, args: dict[str, Any], start: float, new_step: bool) -> dict[str, Any]:
        prefix = args.get('prefix') or ''
        target = self._safe_path(prefix)
        if target is None or not target.exists():
            ms = (time.perf_counter() - start) * 1000
            code = 'PERMISSION_DENIED' if target is None else 'NOT_FOUND'
            err = {'code': code, 'message': f'invalid or missing path: {prefix}'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool='fs_list', arguments=args,
                ok=False, error_code=code, ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        if target.is_file():
            files = [target.relative_to(self._root).as_posix()]
        else:
            files = sorted(
                p.relative_to(self._root).as_posix()
                for p in target.rglob('*')
                if p.is_file() and p.suffix.lower() in ('.md', '.txt')
            )
        body = {'files': files, 'total': {'value': len(files), 'unit': 'files', 'accuracy': 'exact', 'calculation_complete': True, 'scope': 'corpus'}}
        raw = json.dumps(body, ensure_ascii=False)
        ms = (time.perf_counter() - start) * 1000
        self.budget.record_call(ms=ms, response_chars=len(raw), read_chars=0, explicit_read_chars=0, ok=True, new_step=new_step)
        self.trace.append(ToolCallRecord(
            seq=self._seq, step=self.budget.steps, tool='fs_list', arguments=args,
            ok=True, error_code=None, ms=round(ms, 2),
            model_calls=0, embedding_requests=0, rerank_requests=0,
            response_chars=len(raw), read_chars=0, explicit_read_chars=0,
            retrieved_paths=files, total=body['total'],
            coverage={'display_truncated': False, 'execution_partial': False, 'scope_basis': 'corpus'},
        ))
        return {'ok': True, 'data': body}

    def _run_rg(self, args: dict[str, Any], start: float, new_step: bool) -> dict[str, Any]:
        pattern = str(args.get('pattern') or '')
        if not pattern:
            ms = (time.perf_counter() - start) * 1000
            err = {'code': 'INVALID_ARGUMENT', 'message': 'pattern is required'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool='fs_rg', arguments=args,
                ok=False, error_code='INVALID_ARGUMENT', ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        target = self._safe_path(args.get('path'))
        if target is None or not target.exists():
            ms = (time.perf_counter() - start) * 1000
            code = 'PERMISSION_DENIED' if target is None else 'NOT_FOUND'
            err = {'code': code, 'message': f'invalid search path: {args.get("path")}'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool='fs_rg', arguments=args,
                ok=False, error_code=code, ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        max_results = int(args.get('max_results') or 100)
        fixed = bool(args.get('fixed_strings'))
        word = bool(args.get('word_regexp'))
        matches: list[dict[str, Any]] = []
        engine = 'rg' if self._rg_bin else 'python_re'
        if self._rg_bin:
            cmd = [self._rg_bin, '--json', '-n', '--no-heading', '--color', 'never']
            if fixed:
                cmd.append('-F')
            if word:
                cmd.append('-w')
            cmd.extend(['--', pattern, str(target)])
            proc = subprocess.run(cmd, capture_output=True, text=True)
            if proc.returncode not in (0, 1):
                ms = (time.perf_counter() - start) * 1000
                err = {'code': 'REGEX_ERROR', 'message': proc.stderr.strip() or 'rg failed'}
                self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
                self.trace.append(ToolCallRecord(
                    seq=self._seq, step=self.budget.steps, tool='fs_rg', arguments=args,
                    ok=False, error_code='REGEX_ERROR', ms=round(ms, 2),
                    model_calls=0, embedding_requests=0, rerank_requests=0,
                    response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                ))
                return {'ok': False, 'error': err}
            for line in proc.stdout.splitlines():
                ev = json.loads(line)
                if ev.get('type') != 'match':
                    continue
                pdata = ev['data']
                fpath = Path(pdata['path']['text']).resolve()
                try:
                    rel = fpath.relative_to(self._root).as_posix()
                except ValueError:
                    continue
                text = (pdata.get('lines') or {}).get('text', '').rstrip('\n')
                matches.append({'path': rel, 'line_start': pdata.get('line_number'), 'text': text})
        else:
            rx_src = re.escape(pattern) if fixed else pattern
            if word:
                rx_src = rf'\b(?:{rx_src})\b'
            try:
                rx = re.compile(rx_src)
            except re.error as exc:
                ms = (time.perf_counter() - start) * 1000
                err = {'code': 'REGEX_ERROR', 'message': str(exc)}
                self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
                self.trace.append(ToolCallRecord(
                    seq=self._seq, step=self.budget.steps, tool='fs_rg', arguments=args,
                    ok=False, error_code='REGEX_ERROR', ms=round(ms, 2),
                    model_calls=0, embedding_requests=0, rerank_requests=0,
                    response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                ))
                return {'ok': False, 'error': err}
            file_iter = [target] if target.is_file() else sorted(p for p in target.rglob('*') if p.is_file() and p.suffix.lower() in ('.md', '.txt'))
            for fp in file_iter:
                rel = fp.relative_to(self._root).as_posix()
                for ln, line in enumerate(fp.read_text(encoding='utf-8').splitlines(), 1):
                    if rx.search(line):
                        matches.append({'path': rel, 'line_start': ln, 'text': line})

        matches.sort(key=lambda m: (m['path'], m['line_start'] or 0))
        truncated = len(matches) > max_results
        shown = matches[:max_results]
        rem = self.budget.remaining_read_chars()
        clipped_matches: list[dict[str, Any]] = []
        read_chars = 0
        budget_clipped = False
        for m in shown:
            txt, was_clipped = _clip_text_to_budget(m['text'], rem - read_chars)
            read_chars += len(txt)
            clipped_matches.append({**m, 'text': txt, 'truncated': was_clipped})
            if was_clipped:
                budget_clipped = True
                break

        matched_files = sorted({m['path'] for m in matches})
        body = {
            'engine': engine,
            'matches': clipped_matches,
            'matched_files': matched_files,
            'total_matches': len(matches),
            'total_files': len(matched_files),
            'truncated': truncated or budget_clipped,
        }
        raw = json.dumps(body, ensure_ascii=False)
        ms = (time.perf_counter() - start) * 1000
        self.budget.record_call(
            ms=ms, response_chars=len(raw), read_chars=read_chars, explicit_read_chars=0,
            ok=True, new_step=new_step, truncated_by_budget=budget_clipped,
        )
        self.trace.append(ToolCallRecord(
            seq=self._seq, step=self.budget.steps, tool='fs_rg', arguments=args,
            ok=True, error_code=None, ms=round(ms, 2),
            model_calls=0, embedding_requests=0, rerank_requests=0,
            response_chars=len(raw), read_chars=read_chars, explicit_read_chars=0,
            retrieved_paths=matched_files,
            total={'value': len(matches), 'unit': 'matches', 'accuracy': 'exact', 'calculation_complete': not truncated and not budget_clipped, 'scope': 'corpus'},
            coverage={'display_truncated': truncated or budget_clipped, 'execution_partial': False, 'scope_basis': 'corpus'},
            raw_meta={'matched_files_count': len(matched_files), 'engine': engine},
        ))
        return {'ok': True, 'data': body}

    def _run_read(self, args: dict[str, Any], start: float, new_step: bool) -> dict[str, Any]:
        rel = str(args.get('path') or '')
        target = self._safe_path(rel)
        if not rel or target is None or not target.is_file():
            ms = (time.perf_counter() - start) * 1000
            code = 'PERMISSION_DENIED' if target is None else 'NOT_FOUND'
            err = {'code': code, 'message': f'cannot read file: {rel}'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool='fs_read', arguments=args,
                ok=False, error_code=code, ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        full_text = target.read_text(encoding='utf-8')
        if args.get('line_start') is not None or args.get('line_end') is not None:
            lines = full_text.splitlines()
            ls = max(1, int(args.get('line_start') or 1))
            le = min(len(lines), int(args.get('line_end') or len(lines)))
            sliced = '\n'.join(lines[ls - 1:le])
        else:
            off = max(0, int(args.get('offset') or 0))
            length = int(args.get('length') or len(full_text))
            sliced = full_text[off:off + length]

        rem = self.budget.remaining_read_chars()
        text, clipped = _clip_text_to_budget(sliced, rem)
        # 指定的行或字符范围本身也可能只覆盖半个文头，预算未截断并不能证明读全了字段。
        header = re.match(r'\A---\n.*?\n---(?:\n|\Z)', full_text, re.S)
        fields_complete = text.startswith(header[0].rstrip('\n')) if header else text == full_text
        canon = target.relative_to(self._root).as_posix()
        body = {'path': canon, 'text': text, 'truncated': clipped, 'version_tag': 'current'}
        raw = json.dumps(body, ensure_ascii=False)
        ms = (time.perf_counter() - start) * 1000
        self.budget.record_call(
            ms=ms, response_chars=len(raw), read_chars=len(text), explicit_read_chars=len(text),
            ok=True, new_step=new_step, truncated_by_budget=clipped,
        )
        self.trace.append(ToolCallRecord(
            seq=self._seq, step=self.budget.steps, tool='fs_read', arguments=args,
            ok=True, error_code=None, ms=round(ms, 2),
            model_calls=0, embedding_requests=0, rerank_requests=0,
            response_chars=len(raw), read_chars=len(text), explicit_read_chars=len(text),
            retrieved_paths=[canon],
            read_entries=[{'path': canon, 'text': text, 'window_text': '', 'ref': None, 'version_tag': 'current'}],
            raw_meta={'fields_complete': fields_complete},
            coverage={'display_truncated': clipped, 'execution_partial': False, 'scope_basis': 'corpus'},
        ))
        return {'ok': True, 'data': body}


def filter_mcp_tools_for_profile(raw_tools: list[dict[str, Any]], mcp_profile: str) -> list[dict[str, Any]]:
    """Adapt advertised MCP tools to match the target control group's visible schema surface."""
    tools = json.loads(json.dumps(raw_tools, ensure_ascii=False))
    for t in tools:
        if t.get('name') != 'ask':
            continue
        props = (t.get('inputSchema') or {}).get('properties')
        if not isinstance(props, dict):
            continue
        if mcp_profile == 'main_baseline':
            props.pop('semantic', None)
            props.pop('schedule', None)
            props.pop('schedule_budget', None)
        elif mcp_profile in ('pr19', 'phase_a'):
            # Groups C, D, E keep C3 bounded scheduling strictly OFF/unadvertised.
            props.pop('schedule', None)
            props.pop('schedule_budget', None)
    return tools


class McpToolSandbox(ToolSandbox):
    """Groups B–F sandbox: normal user-facing XRAG MCP tools ONLY. Zero raw filesystem access."""

    surface_kind = 'mcp'

    def __init__(
        self,
        mcp_client: Any,
        models: Any,
        budget: BudgetTracker,
        *,
        mcp_profile: str,
        authorized_kbs: list[str],
        historical_refs: set[str] | None = None,
        compact: bool = False,
    ):
        super().__init__(budget)
        self._mcp = mcp_client
        self._models = models
        self._profile = mcp_profile
        self._authorized_kbs = list(authorized_kbs)
        self._historical_refs = set(historical_refs or set())
        self._compact = compact

        init_resp = self._mcp.rpc('initialize', {
            'protocolVersion': '2025-06-18',
            'capabilities': {},
            'clientInfo': {'name': f'c4-agent-eval-{mcp_profile}', 'version': '1'},
        })
        server_instr = ((init_resp.get('result') or {}).get('instructions')) or ''
        self.instructions = MAIN_BASELINE_MCP_INSTRUCTIONS if mcp_profile == 'main_baseline' else server_instr

        listed = self._mcp.rpc('tools/list', {})
        raw_tools = ((listed.get('result') or {}).get('tools')) or []
        self._schemas = filter_mcp_tools_for_profile(raw_tools, mcp_profile)
        self._allowed = {t['name'] for t in self._schemas}
        self._compact_tools = {
            t['name'] for t in self._schemas
            if 'compact' in (t.get('inputSchema') or {}).get('properties', {})
        }
        if compact and not self._compact_tools:
            raise ValueError('目标 MCP 没有提供 compact 参数，请用支持精简响应的程序评测')

    def tool_schemas(self) -> list[dict[str, Any]]:
        return json.loads(json.dumps(self._schemas, ensure_ascii=False))

    def _snapshot_models(self) -> dict[str, int]:
        if self._models is None:
            return {'embedding_requests': 0, 'rerank_requests': 0}
        return self._models.snapshot()

    def call(self, tool_name: str, arguments: dict[str, Any] | None = None, *, new_step: bool = True) -> dict[str, Any]:
        args = dict(arguments or {})
        try:
            self.budget.check_before_call(new_step=new_step)
        except BudgetExceededError as exc:
            return {'ok': False, 'error': {'code': 'BUDGET_EXCEEDED', 'message': str(exc), 'dimension': exc.dimension}}

        self._seq += 1
        start = time.perf_counter()

        if tool_name not in self._allowed:
            ms = (time.perf_counter() - start) * 1000
            err = {'code': 'TOOL_UNAVAILABLE', 'message': f'tool not advertised in MCP profile {self._profile}: {tool_name}'}
            self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                ok=False, error_code='TOOL_UNAVAILABLE', ms=round(ms, 2),
                model_calls=0, embedding_requests=0, rerank_requests=0,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        # Enforce schema restrictions across control groups:
        # - Group B (main_baseline): ask does not accept `semantic`, `schedule`, or `schedule_budget`.
        # - Groups C, D, E (pr19 / phase_a): ask does not accept `schedule` or `schedule_budget`.
        if tool_name == 'ask':
            if self._profile == 'main_baseline' and 'semantic' in args:
                ms = (time.perf_counter() - start) * 1000
                err = {'code': 'INVALID_ARGUMENT', 'message': 'main baseline ask schema does not support semantic parameter'}
                self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
                self.trace.append(ToolCallRecord(
                    seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                    ok=False, error_code='INVALID_ARGUMENT', ms=round(ms, 2),
                    model_calls=0, embedding_requests=0, rerank_requests=0,
                    response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                ))
                return {'ok': False, 'error': err}
            if self._profile != 'c3_scheduled' and ('schedule' in args or 'schedule_budget' in args):
                ms = (time.perf_counter() - start) * 1000
                err = {'code': 'INVALID_ARGUMENT', 'message': f'MCP profile {self._profile} does not permit experimental C3 schedule parameter'}
                self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
                self.trace.append(ToolCallRecord(
                    seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                    ok=False, error_code='INVALID_ARGUMENT', ms=round(ms, 2),
                    model_calls=0, embedding_requests=0, rerank_requests=0,
                    response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                ))
                return {'ok': False, 'error': err}

        # Enforce authorized KB boundaries.
        req_kbs = args.get('kbs')
        if req_kbs is not None:
            unauthorized = [kb for kb in req_kbs if kb not in self._authorized_kbs]
            if unauthorized:
                ms = (time.perf_counter() - start) * 1000
                err = {'code': 'PERMISSION_DENIED', 'message': f'unauthorized kbs requested: {unauthorized}'}
                self.budget.record_call(ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0, ok=False, new_step=new_step)
                self.trace.append(ToolCallRecord(
                    seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                    ok=False, error_code='PERMISSION_DENIED', ms=round(ms, 2),
                    model_calls=0, embedding_requests=0, rerank_requests=0,
                    response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                ))
                return {'ok': False, 'error': err}
        elif self._authorized_kbs and tool_name not in ('kb_discover',) and not (tool_name == 'files_read' and 'ref' in args):
            args['kbs'] = list(self._authorized_kbs)

        if self._compact and tool_name in self._compact_tools:
            args['compact'] = True
        before = self._snapshot_models()
        resp = self._mcp.rpc('tools/call', {'name': tool_name, 'arguments': args})
        ms = (time.perf_counter() - start) * 1000
        after = self._snapshot_models()
        emb_calls = max(0, after.get('embedding_requests', 0) - before.get('embedding_requests', 0))
        rr_calls = max(0, after.get('rerank_requests', 0) - before.get('rerank_requests', 0))

        if 'error' in resp:
            code = f"RPC_{resp['error'].get('code')}"
            err = {'code': code, 'message': resp['error'].get('message', '')}
            self.budget.record_call(
                ms=ms, response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
                embedding_requests=emb_calls, rerank_requests=rr_calls, ok=False, new_step=new_step,
            )
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                ok=False, error_code=code, ms=round(ms, 2),
                model_calls=emb_calls + rr_calls, embedding_requests=emb_calls, rerank_requests=rr_calls,
                response_chars=len(json.dumps(err)), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        res = resp.get('result') or {}
        raw_text = ((res.get('content') or [{}])[0]).get('text', '{}')
        body = json.loads(raw_text)
        if res.get('isError'):
            err = body.get('error') or {'code': 'TOOL_ERROR', 'message': raw_text}
            code = err.get('code') or 'TOOL_ERROR'
            self.budget.record_call(
                ms=ms, response_chars=len(raw_text), read_chars=0, explicit_read_chars=0,
                embedding_requests=emb_calls, rerank_requests=rr_calls, ok=False, new_step=new_step,
            )
            self.trace.append(ToolCallRecord(
                seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
                ok=False, error_code=code, ms=round(ms, 2),
                model_calls=emb_calls + rr_calls, embedding_requests=emb_calls, rerank_requests=rr_calls,
                response_chars=len(raw_text), read_chars=0, explicit_read_chars=0,
            ))
            return {'ok': False, 'error': err}

        # Account for read characters & enforce read character budget on delivered text.
        rem = self.budget.remaining_read_chars()
        budget_clipped = False
        read_chars = 0
        explicit_read_chars = 0
        retrieved_paths: list[str] = []
        support_refs: list[str] = []
        read_entries: list[dict[str, Any]] = []
        chunk_entries: list[dict[str, Any]] = []

        # 单条原文、批量回读和图查询附带的证据共用同一阅读预算，按实际交付顺序扣减。
        data = body.get('data') or {}
        batch = data if tool_name == 'files_read' else (data.get('evidence') or {})
        sources = [entry['data'] for entry in batch.get('reads', []) if entry.get('data')]
        if tool_name == 'files_read' and 'reads' not in data:
            sources = [data]
        for source in sources:
            path = source.get('path') or ''
            win_obj = source.get('window') or {}
            text, clipped = _clip_text_to_budget(source.get('text') or '', rem - read_chars)
            read_chars += len(text)
            window, clipped_window = _clip_text_to_budget(win_obj.get('text') or '', rem - read_chars)
            read_chars += len(window)
            if clipped:
                source['text'] = text
                source['budget_truncated'] = True
            if clipped_window:
                win_obj['text'] = window
                win_obj['budget_truncated'] = True
            budget_clipped = budget_clipped or clipped or clipped_window
            ref_arg = source.get('ref') or args.get('ref')
            if path:
                retrieved_paths.append(path)
            span = _document_span(source, text)
            read_entries.append({
                'path': path,
                'kb': source.get('kb'),
                'edition_id': source.get('edition_id'),
                'kind': source.get('kind'),
                'content_truncated': clipped or source.get('next_offset') is not None,
                'text': text,
                'whole_document': span == (0, len(text)),
                'document_span': span,
                'window_text': window,
                'ref': ref_arg,
                'version_tag': source.get('freshness') or ('historical' if ref_arg in self._historical_refs else 'current'),
            })
        explicit_read_chars = read_chars
        if tool_name != 'files_read':
            items = body.get('items') or []
            seen_paths = list(dict.fromkeys(retrieved_paths))
            for it in items:
                p = it.get('path')
                if p:
                    if p not in seen_paths:
                        seen_paths.append(p)
                for sr in it.get('support_refs') or []:
                    if sr and sr not in support_refs:
                        support_refs.append(sr)
                for edge in it.get('edges') or []:
                    ep = edge.get('path')
                    if ep and ep not in seen_paths:
                        seen_paths.append(ep)
                t = it.get('text') or ''
                # 文件列表也能签发引用。只记录实际返回的来源，不补读正文。
                if t or (p and it.get('ref')):
                    clipped_t, was_c = _clip_text_to_budget(t, max(0, rem - read_chars))
                    read_chars += len(clipped_t)
                    if was_c:
                        it['text'] = clipped_t
                        it['content_truncated'] = True
                        budget_clipped = True
                    chunk_entries.append({
                        'path': p or '',
                        'kb': it.get('kb'),
                        'edition_id': it.get('edition_id'),
                        'text': clipped_t,
                        'kind': it.get('kind') or 'chunk',
                        'line_start': it.get('line_start'),
                        'unit': (body.get('total') or {}).get('unit'),
                        'content_truncated': bool(it.get('content_truncated')) or was_c,
                        'ref': it.get('ref'),
                        'routes': list(it.get('routes') or []),
                        'ranking': it.get('ranking'),
                    })
            retrieved_paths = seen_paths

        raw_meta: dict[str, Any] = {}
        if body.get('result_id'):
            raw_meta['result_id'] = body['result_id']
        if body.get('summary_ref'):
            raw_meta.update(summary_ref=body['summary_ref'], query_id=body.get('query_id'), summary_kbs=body.get('kbs'))
        if tool_name == 'data_aggregate':
            raw_meta['aggregate'] = data
        if (tool_name == 'files_read' and args.get('ref') and data.get('kind') == 'aggregate'
                and not data.get('path') and data.get('ref', args['ref']) == args['ref']):
            # 结构化统计没有文件路径。只保留本次实际回读的结果身份和统计口径。
            raw_meta['summary_read'] = {k: data.get(k) for k in ('result_id', 'query_id', 'metric', 'coverage', 'data')}
        if body.get('saved_scope'):
            raw_meta['saved_basis'] = body['saved_scope'].get('basis')
        if 'reads' in batch:
            raw_meta['source_reads'] = sum(1 for entry in batch['reads'] if entry.get('status') != 'budget_exhausted')
        sched_meta = ((body.get('strategy') or {}).get('schedule')) if isinstance(body.get('strategy'), dict) else None
        if isinstance(sched_meta, dict) and sched_meta.get('enabled'):
            rb_meta = sched_meta.get('readback') if isinstance(sched_meta.get('readback'), dict) else None
            raw_meta['c3_schedule'] = {
                'enabled': True,
                'mode': sched_meta.get('mode'),
                'follow_up_action': sched_meta.get('follow_up_action'),
                'trigger': sched_meta.get('trigger'),
                'stop_reason': sched_meta.get('stop_reason'),
                'stop_detail': sched_meta.get('stop_detail'),
                'fallback_to_baseline': bool(sched_meta.get('fallback_to_baseline')),
                'steps_executed': int(sched_meta.get('steps_executed') or 0),
                'calls_used': int(sched_meta.get('calls_used') or 0),
                'extra_chars_used': int(sched_meta.get('extra_chars_used') or 0),
                'model_calls_used': int(sched_meta.get('model_calls_used') or 0),
                'added_candidates': int(sched_meta.get('added_candidates') or 0),
                'promoted_candidates': int(sched_meta.get('promoted_candidates') or 0),
                'code_variant_mode': sched_meta.get('code_variant_mode'),
                'readback': {
                    'path': rb_meta.get('path'),
                    'freshness': rb_meta.get('freshness'),
                    'line_start': rb_meta.get('line_start'),
                    'line_end': rb_meta.get('line_end'),
                    'extra_chars': rb_meta.get('extra_chars'),
                    'added_chunk_ref': rb_meta.get('added_chunk_ref'),
                } if rb_meta else None,
            }

        self.budget.record_call(
            ms=ms, response_chars=len(raw_text), read_chars=read_chars,
            explicit_read_chars=explicit_read_chars,
            embedding_requests=emb_calls, rerank_requests=rr_calls,
            ok=True, new_step=new_step, truncated_by_budget=budget_clipped,
        )
        self.trace.append(ToolCallRecord(
            seq=self._seq, step=self.budget.steps, tool=tool_name, arguments=args,
            ok=True, error_code=None, ms=round(ms, 2),
            model_calls=emb_calls + rr_calls, embedding_requests=emb_calls, rerank_requests=rr_calls,
            response_chars=len(raw_text), read_chars=read_chars, explicit_read_chars=explicit_read_chars,
            retrieved_paths=retrieved_paths, support_refs=support_refs, read_entries=read_entries, chunk_entries=chunk_entries,
            total=body.get('total'), coverage=body.get('coverage'),
            handle=body.get('handle'), next_cursor=body.get('next_cursor'),
            cache_complete=body.get('cache_complete'),
            raw_meta=raw_meta,
        ))
        return {'ok': True, 'data': body}


# ---------- submission & executor interfaces ----------

@dataclass
class AgentSubmission:
    verdict: str  # answered | absent_confirmed | absent_insufficient_evidence | not_found | unsupported_capability | budget_exhausted | error
    answer: str = ''
    entities: list[str] = field(default_factory=list)
    citations: list[dict[str, Any]] = field(default_factory=list)
    count_claim: dict[str, Any] | None = None
    completeness_claim: bool | None = None
    notes: list[str] = field(default_factory=list)
    usage: dict[str, Any] | None = None

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> 'AgentSubmission':
        cits = []
        for c in data.get('citations') or []:
            if isinstance(c, str):
                cits.append({'path': c})
            elif isinstance(c, dict):
                cits.append(dict(c))
        return cls(
            verdict=str(data.get('verdict') or 'error'),
            answer=str(data.get('answer') or ''),
            entities=[str(x) for x in (data.get('entities') or [])],
            citations=cits,
            count_claim=dict(data['count_claim']) if isinstance(data.get('count_claim'), dict) else None,
            completeness_claim=data.get('completeness_claim'),
            notes=[str(x) for x in (data.get('notes') or [])],
            usage=dict(data['usage']) if isinstance(data.get('usage'), dict) else None,
        )


class AgentExecutor:
    """Pluggable interface for offline deterministic policies and live LLM / external agents."""

    name: str = 'abstract'
    execution_mode: str = 'offline_deterministic'
    model_id: str | None = None
    reasoning_effort: str | None = None
    is_live_paid_model: bool = False

    def run(self, payload: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        raise NotImplementedError


class CallableAgentAdapter(AgentExecutor):
    """Wraps a Python callable `(payload, sandbox) -> dict | AgentSubmission` as an isolated executor."""

    def __init__(
        self,
        fn: Callable[[dict[str, Any], ToolSandbox], Any],
        *,
        name: str = 'callable_adapter',
        execution_mode: str = 'custom_callable',
        model_id: str | None = None,
        reasoning_effort: str | None = None,
        is_live_paid_model: bool = False,
    ):
        self._fn = fn
        self.name = name
        self.execution_mode = execution_mode
        self.model_id = model_id
        self.reasoning_effort = reasoning_effort
        self.is_live_paid_model = is_live_paid_model

    def run(self, payload: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        raw = self._fn(payload, sandbox)
        sub = raw if isinstance(raw, AgentSubmission) else AgentSubmission.from_dict(raw or {})
        if sub.usage:
            sandbox.budget.record_llm_usage(sub.usage)
        return sub


class ExternalCommandAgentAdapter(AgentExecutor):
    """Pluggable external/live agent protocol over line-delimited JSON stdio.

    Protocol:
      Harness -> Agent: {"type": "start", "payload": <isolated ExecutorPayload>}
      Agent -> Harness: {"type": "tool_call", "tool": "...", "arguments": {...}}
      Harness -> Agent: {"type": "tool_result", "result": {...}, "budget": {...}}
      Agent -> Harness: {"type": "final", "submission": {...}}
    """

    def __init__(
        self,
        argv: list[str],
        *,
        model_id: str,
        reasoning_effort: str | None = None,
        allow_live_model: bool = False,
        timeout_sec: float = 60.0,
    ):
        if not allow_live_model:
            raise RuntimeError(
                'ExternalCommandAgentAdapter blocked by default (PLAN §6: 合成回归不使用收费模型). '
                'Pass allow_live_model=True / --allow-live-model explicitly to execute live runs.'
            )
        self.argv = list(argv)
        self.name = f'external_cmd:{Path(argv[0]).name}'
        self.execution_mode = 'live_external'
        self.model_id = model_id
        self.reasoning_effort = reasoning_effort
        self.is_live_paid_model = True
        self.timeout_sec = timeout_sec

    def run(self, payload: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        proc = subprocess.Popen(
            self.argv,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        assert proc.stdin is not None and proc.stdout is not None
        try:
            proc.stdin.write(json.dumps({'type': 'start', 'payload': payload}, ensure_ascii=False) + '\n')
            proc.stdin.flush()
            while True:
                line = proc.stdout.readline()
                if not line:
                    stderr = proc.stderr.read() if proc.stderr else ''
                    return AgentSubmission(verdict='error', notes=[f'external agent exited early: {stderr.strip()}'])
                msg = json.loads(line)
                mtype = msg.get('type')
                if mtype == 'tool_call':
                    res = sandbox.call(str(msg.get('tool') or ''), msg.get('arguments') or {})
                    proc.stdin.write(json.dumps({
                        'type': 'tool_result',
                        'result': res,
                        'budget': sandbox.budget.snapshot(),
                    }, ensure_ascii=False) + '\n')
                    proc.stdin.flush()
                elif mtype == 'final':
                    sub = AgentSubmission.from_dict(msg.get('submission') or {})
                    if sub.usage:
                        sandbox.budget.record_llm_usage(sub.usage)
                    return sub
                else:
                    return AgentSubmission(verdict='error', notes=[f'unknown external agent message type: {mtype}'])
        finally:
            for pipe in (proc.stdin, proc.stdout, proc.stderr):
                if pipe is not None:
                    try:
                        pipe.close()
                    except Exception:
                        pass
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)


# ---------- deterministic offline policies (zero leakage!) ----------

_CODE_RX = re.compile(r'\b([A-Za-z]{1,4}-?\d{2,5})\b')
_ENTITY_RX = re.compile(r'(站点S\d+|网关G\d+|组件[A-Za-z0-9]+|固件F\d+)')
_YEAR_RX = re.compile(r'\b(20\d{2})\b')
_PRODUCT_RX = re.compile(r'\b(VSU|ABC)\b')
_CASE_ID_RX = re.compile(r'\b(C\d+)\b')


def _fullwidth_variant_regex(code: str) -> str:
    """Build bounded RE2 pattern allowing optional hyphen and ASCII/full-width equivalents."""
    chars = []
    compact = code.replace('-', '')
    for idx, ch in enumerate(compact):
        if idx > 0 and compact[idx - 1].isalpha() and ch.isdigit():
            chars.append('[-－]?')
        if 'A' <= ch <= 'Z':
            fw = chr(ord(ch) + 0xFEE0)
            chars.append(f'[{ch}{ch.lower()}{fw}]')
        elif 'a' <= ch <= 'z':
            up = ch.upper()
            fw = chr(ord(up) + 0xFEE0)
            chars.append(f'[{up}{ch}{fw}]')
        elif '0' <= ch <= '9':
            fw = chr(ord(ch) + 0xFEE0)
            chars.append(f'[{ch}{fw}]')
        else:
            chars.append(re.escape(ch))
    # Bounded so E203 does not match E2030 / E2031
    return r'(?:^|[^A-Za-z0-9Ａ-Ｚａ-ｚ０-９_-])' + ''.join(chars) + r'(?:$|[^A-Za-z0-9Ａ-Ｚａ-ｚ０-９_-])'


def _parse_front_matter(text: str) -> tuple[dict[str, Any], str]:
    if not text.startswith('---\n'):
        return {}, text
    parts = text.split('---', 2)
    if len(parts) < 3:
        return {}, text
    meta: dict[str, Any] = {}
    for line in parts[1].splitlines():
        if ':' not in line:
            continue
        k, v = line.split(':', 1)
        k, v = k.strip(), v.strip()
        if v.startswith('[') and v.endswith(']'):
            meta[k] = [x.strip().strip('"\'') for x in v[1:-1].split(',') if x.strip()]
        elif v.isdigit():
            meta[k] = int(v)
        else:
            meta[k] = v.strip('"\'')
    return meta, parts[2]


def _extract_case_id(path: str, text: str) -> str | None:
    m = _CASE_ID_RX.search(text)
    if m:
        return m.group(1)
    stem = Path(path).stem.upper()
    if re.fullmatch(r'C\d+', stem):
        return stem
    return None


def _is_negated_recurrence(text: str) -> bool:
    return any(neg in text for neg in ('未再复发', '没有复发', '无复发', '未复发'))


def _is_positive_recurrence(text: str) -> bool:
    return '复发' in text and not _is_negated_recurrence(text)


def _extract_question_cues(question: str) -> dict[str, Any]:
    codes = list(dict.fromkeys(_CODE_RX.findall(question)))
    entities = list(dict.fromkeys(_ENTITY_RX.findall(question)))
    years = [int(y) for y in dict.fromkeys(_YEAR_RX.findall(question))]
    products = list(dict.fromkeys(_PRODUCT_RX.findall(question)))
    want_done = any(w in question for w in ('已完成', '整改完成', '整改已经完成'))
    want_open = any(w in question for w in ('整改中', '尚未完成', '还没整改完', '未完成'))
    is_version_hist = any(w in question for w in ('改版前', '原版本', '旧版')) and ('超时' in question or '引用' in question)
    is_version_curr = ('更新后' in question or '当前' in question) and '默认超时' in question
    is_count_files = any(w in question for w in ('多少份', '几份文件', '有几份', '共有几份', '文件数'))
    is_count_chunks = any(w in question for w in ('多少个段落', '几个段落', '文本块', '块数'))
    is_relation = bool(entities) and any(w in question for w in ('哪些网关', '哪些组件', '部署在', '关联', '中间对象', '依赖', '使用'))
    is_absent_probe = any(w in question for w in ('保修期', '出厂日期'))
    wants_variants = any(w in question for w in ('不同写法', '旧扫描件', '旧版固件编号'))
    wants_recurrence = '复发' in question
    wants_unannotated = any(w in question for w in ('尚未更新到拓扑图', '现场巡检记录'))
    return {
        'codes': codes,
        'entities': entities,
        'years': years,
        'products': products,
        'want_done': want_done,
        'want_open': want_open,
        'is_version_hist': is_version_hist,
        'is_version_curr': is_version_curr,
        'is_count_files': is_count_files,
        'is_count_chunks': is_count_chunks,
        'is_relation': is_relation,
        'is_absent_probe': is_absent_probe,
        'wants_variants': wants_variants,
        'wants_recurrence': wants_recurrence,
        'wants_unannotated': wants_unannotated,
    }


def _chunk_belongs_to_other_code(text: str, query_code: str) -> bool:
    """Return True if a section heading explicitly names a different code identifier."""
    first_line = (text.strip().splitlines() or [''])[0]
    if not first_line.startswith('#'):
        return False
    heading_codes = _CODE_RX.findall(first_line)
    if not heading_codes:
        return False
    norm_q = query_code.replace('-', '').upper()
    return all(hc.replace('-', '').upper() != norm_q for hc in heading_codes)


def _heading_only(text: str) -> bool:
    return bool(re.fullmatch(r'#{1,6}[ \t]+[^\n]+', text.strip()))


def _extract_symptom_keywords(question: str) -> str:
    candidates = ['运行记录', '八个小时', '报表', '时间', '时区', '断档', '证书', '默认超时', '保修期', '复发', '整改']
    found = [w for w in candidates if w in question]
    if found:
        return ' '.join(found[:2])
    tokens = re.findall(r'[\u4e00-\u9fffA-Za-z0-9-]+', question)
    return ' '.join(tokens[:3])


class DeterministicPolicyExecutor(AgentExecutor):
    """Offline reproducible baseline agent strictly conditioned ONLY on `payload` & tool outputs.

    Never reads task IDs, rubrics, or ideal plans. Differences across Groups A–F come solely
    from the visible tool schemas, MCP instructions, optional retrieval Skill text, and C3 hook.
    """

    def __init__(self, *, query_helpers: bool = False):
        self.query_helpers = query_helpers
        self.name = 'deterministic_query_helpers' if query_helpers else 'deterministic_offline_policy'
        self.execution_mode = 'offline_deterministic'
        self.model_id = None
        self.reasoning_effort = None
        self.is_live_paid_model = False

    def run(self, payload: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        task = payload['task']
        question = task['question']
        vctx = task.get('version_context') or {}
        tools_by_name = {t['name']: t for t in payload.get('tools') or []}
        instructions = payload.get('instructions') or ''
        guidance = payload.get('guidance') or ''
        c3_enabled = bool((payload.get('group') or {}).get('c3_scheduling'))

        if 'fs_rg' in tools_by_name:
            return self._run_fs_rg(question, vctx, sandbox)
        return self._run_mcp(question, vctx, tools_by_name, instructions, guidance, c3_enabled, sandbox,
                             known_kb=len(task.get('kbs') or []) == 1)

    # ---- Group A: Directory + rg + file read ----

    def _run_fs_rg(self, question: str, vctx: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        cues = _extract_question_cues(question)

        # Historical version question: plain filesystem has no version history!
        if cues['is_version_hist'] or vctx.get('version_mode') == 'historical_ref':
            listed = sandbox.call('fs_list', {'prefix': 'manual'})
            return AgentSubmission(
                verdict='unsupported_capability',
                answer='当前仅具备本地目录与文件读取能力，磁盘文件已覆盖为最新内容，无法回读改版前的历史版本。',
                notes=['fs_rg_no_version_history', f"listed_ok={listed.get('ok')}"],
            )

        # Current version question
        if cues['is_version_curr']:
            rg = sandbox.call('fs_rg', {'pattern': '默认超时', 'fixed_strings': True})
            files = (rg.get('data') or {}).get('matched_files') or []
            if not files:
                return AgentSubmission(verdict='not_found', answer='未找到默认超时配置说明。')
            rd = sandbox.call('fs_read', {'path': files[0]})
            text = (rd.get('data') or {}).get('text') or ''
            return AgentSubmission(
                verdict='answered',
                answer=text.strip(),
                citations=[{'path': files[0], 'version_tag': 'current'}],
            )

        # Count questions
        if cues['is_count_files'] or cues['is_count_chunks']:
            if cues['codes']:
                code = cues['codes'][0]
                rg = sandbox.call('fs_rg', {'pattern': code, 'word_regexp': True})
                data = rg.get('data') or {}
                files = data.get('matched_files') or []
                total_matches = int(data.get('total_matches') or 0)
                if cues['is_count_chunks']:
                    # Plain rg only knows line matches, not XRAG chunk boundaries.
                    return AgentSubmission(
                        verdict='answered',
                        answer=f'rg 共检索到 {total_matches} 处行匹配（文件 {len(files)} 份）。',
                        citations=[{'path': f} for f in files],
                        count_claim={
                            'value': total_matches,
                            'unit': 'matches',
                            'scope': 'corpus',
                            'exact': True,
                            'complete': not bool(data.get('truncated')),
                        },
                        notes=['fs_rg_lacks_chunk_boundary_unit'],
                    )
                return AgentSubmission(
                    verdict='answered',
                    answer=f'共有 {len(files)} 份文件提到 {code}。',
                    citations=[{'path': f} for f in files],
                    count_claim={
                        'value': len(files),
                        'unit': 'files',
                        'scope': 'corpus',
                        'exact': True,
                        'complete': not bool(data.get('truncated')),
                    },
                )
            if cues['products'] or cues['years']:
                return self._fs_filter_cases(cues, sandbox, count_only=True)

        # Metadata / case condition / negation questions
        if cues['products'] or cues['years'] or cues['want_done'] or cues['want_open']:
            return self._fs_filter_cases(cues, sandbox, count_only=False)

        # Relation questions via rg + read
        if cues['is_relation']:
            return self._fs_relation(question, cues, sandbox)

        # Code questions via rg + read (literal word-bounded rg misses fullwidth & hyphen variants)
        if cues['codes']:
            code = cues['codes'][0]
            rg = sandbox.call('fs_rg', {'pattern': code, 'word_regexp': True})
            files = (rg.get('data') or {}).get('matched_files') or []
            if not files:
                return AgentSubmission(verdict='not_found', answer=f'未在目录中找到 {code}。')
            snippets = []
            cits = []
            for f in files[:3]:
                rd = sandbox.call('fs_read', {'path': f})
                if rd.get('ok'):
                    text = (rd.get('data') or {}).get('text') or ''
                    section = self._extract_code_section(text, code)
                    snippets.append(section)
                    cits.append({'path': f})
            return AgentSubmission(
                verdict='answered',
                answer='\n'.join(snippets),
                entities=[code],
                citations=cits,
            )

        # Absent / symptom queries
        kw = _extract_symptom_keywords(question)
        if cues['is_absent_probe']:
            term = '保修期' if '保修期' in question else '出厂日期'
            rg = sandbox.call('fs_rg', {'pattern': term, 'fixed_strings': True})
            if not rg.get('ok'):
                return AgentSubmission(verdict='error', answer='目录检索失败。')
            if not (rg.get('data') or {}).get('matched_files'):
                return AgentSubmission(
                    verdict='absent_confirmed',
                    answer=f'在目录全部文档中检索“{term}”均无匹配，现有资料未提供该信息。',
                )
        rg = sandbox.call('fs_rg', {'pattern': kw.split()[0], 'fixed_strings': True})
        files = (rg.get('data') or {}).get('matched_files') or []
        if not files:
            return AgentSubmission(verdict='not_found', answer=f'未找到与“{kw}”相关的记录。')
        rd = sandbox.call('fs_read', {'path': files[0]})
        text = (rd.get('data') or {}).get('text') or ''
        return AgentSubmission(
            verdict='answered',
            answer=text.strip(),
            citations=[{'path': files[0]}],
        )

    def _extract_code_section(self, text: str, code: str) -> str:
        sections = re.split(r'\n(?=## )', text)
        for sec in sections:
            if re.search(rf'(?:^|\W){re.escape(code)}(?:$|\W)', sec):
                return sec.strip()
        return text.strip()

    def _fs_filter_cases(self, cues: dict[str, Any], sandbox: ToolSandbox, *, count_only: bool) -> AgentSubmission:
        listed = sandbox.call('fs_list', {'prefix': 'cases'})
        if not listed.get('ok'):
            return AgentSubmission(verdict='error', answer='无法列出案例文件。')
        files = (listed.get('data') or {}).get('files') or []
        matched_docs: list[tuple[str, dict[str, Any], str]] = []
        for f in files:
            rd = sandbox.call('fs_read', {'path': f})
            if not rd.get('ok') or (rd.get('data') or {}).get('truncated'):
                return AgentSubmission(verdict='error', answer='案例文件未读完，无法确认筛选结果。')
            text = (rd.get('data') or {}).get('text') or ''
            meta, body = _parse_front_matter(text)
            if not meta:
                continue
            if cues['products']:
                prods = meta.get('products') or []
                if isinstance(prods, str):
                    prods = [prods]
                if not all(p in prods for p in cues['products']):
                    continue
            if cues['years'] and meta.get('year') not in cues['years']:
                continue
            if cues['want_done'] and meta.get('status') != 'done':
                continue
            if cues['want_open'] and meta.get('status') != 'open':
                continue
            matched_docs.append((f, meta, body))

        if count_only:
            return AgentSubmission(
                verdict='answered',
                answer=f'符合条件的案例共有 {len(matched_docs)} 份文件。',
                citations=[{'path': f} for f, _, _ in matched_docs],
                count_claim={
                    'value': len(matched_docs),
                    'unit': 'files',
                    'scope': 'corpus',
                    'exact': True,
                    'complete': True,
                },
            )

        if not matched_docs:
            return AgentSubmission(verdict='absent_confirmed', answer='指定过滤条件下未找到任何匹配的案例。')

        if cues['wants_recurrence']:
            pos_entities, pos_cits, neg_notes, all_cits = [], [], [], []
            for f, _meta, body in matched_docs:
                cid = _extract_case_id(f, body) or Path(f).stem
                all_cits.append({'path': f})
                if _is_positive_recurrence(body):
                    pos_entities.append(cid)
                    pos_cits.append({'path': f})
                elif _is_negated_recurrence(body):
                    neg_notes.append(f'{cid} 原文写明此后未再复发')
            if neg_notes:
                ans = f"已完成整改的案例中，真正复发的是 {', '.join(pos_entities)}；另外 {'; '.join(neg_notes)}。"
                return AgentSubmission(verdict='answered', answer=ans, entities=pos_entities, citations=all_cits)
            ans = f"符合条件的复发案例为 {', '.join(pos_entities)}。"
            return AgentSubmission(verdict='answered', answer=ans, entities=pos_entities, citations=pos_cits)

        entities = [_extract_case_id(f, body) or Path(f).stem for f, _, body in matched_docs]
        return AgentSubmission(
            verdict='answered',
            answer=f"符合条件的案例为：{', '.join(entities)}。",
            entities=entities,
            citations=[{'path': f} for f, _, _ in matched_docs],
            completeness_claim=True,
        )

    def _fs_relation(self, question: str, cues: dict[str, Any], sandbox: ToolSandbox) -> AgentSubmission:
        seed = cues['entities'][0]
        rg1 = sandbox.call('fs_rg', {'pattern': seed, 'fixed_strings': True})
        files1 = (rg1.get('data') or {}).get('matched_files') or []
        read_texts: dict[str, str] = {}
        for f in files1[:3]:
            rd = sandbox.call('fs_read', {'path': f})
            if rd.get('ok'):
                read_texts[f] = (rd.get('data') or {}).get('text') or ''

        # Two-hop: 站点S2 -> 网关G2 -> 组件B
        if seed.startswith('站点') and '组件' in question:
            gateways = list(dict.fromkeys(re.findall(r'网关G\d+', '\n'.join(read_texts.values()))))
            for gw in gateways[:2]:
                rg2 = sandbox.call('fs_rg', {'pattern': gw, 'fixed_strings': True})
                for f in (rg2.get('data') or {}).get('matched_files') or []:
                    if f not in read_texts:
                        rd = sandbox.call('fs_read', {'path': f})
                        if rd.get('ok'):
                            read_texts[f] = (rd.get('data') or {}).get('text') or ''
            comps = list(dict.fromkeys(re.findall(r'组件[A-Za-z0-9]+', '\n'.join(read_texts.values()))))
            return AgentSubmission(
                verdict='answered' if comps else 'not_found',
                answer=f"{seed} 上的网关（{', '.join(gateways)}）使用了组件：{', '.join(comps)}。",
                entities=comps,
                citations=[{'path': f} for f in sorted(read_texts)],
            )

        # Path between two entities
        if len(cues['entities']) >= 2 and '中间对象' in question:
            all_e = set(re.findall(r'(?:站点S\d+|网关G\d+|组件[A-Za-z0-9]+|固件F\d+)', '\n'.join(read_texts.values())))
            mid = sorted(all_e - set(cues['entities']))
            # Prefer objects appearing on lines with either endpoint
            filtered_mid = [m for m in mid if any(m in ln and any(ep in ln for ep in cues['entities']) for txt in read_texts.values() for ln in txt.splitlines())]
            final = filtered_mid or mid
            return AgentSubmission(
                verdict='answered' if final else 'not_found',
                answer=f"{cues['entities'][0]} 与 {cues['entities'][1]} 通过 {', '.join(final)} 关联。",
                entities=final,
                citations=[{'path': f} for f in sorted(read_texts)],
            )

        # Reverse lookup: 哪些网关使用组件B
        if '网关' in question and seed.startswith('组件'):
            gws = sorted(set(re.findall(r'网关G\d+', '\n'.join(read_texts.values()))))
            return AgentSubmission(
                verdict='answered' if gws else 'not_found',
                answer=f"使用 {seed} 的网关包括：{', '.join(gws)}。",
                entities=gws,
                citations=[{'path': f} for f in sorted(read_texts)],
            )
        return AgentSubmission(verdict='not_found', answer='未能解析关系结果。')

    # ---- Groups B–F: XRAG MCP Surface ----

    def _run_mcp(
        self,
        question: str,
        vctx: dict[str, Any],
        tools_by_name: dict[str, dict[str, Any]],
        instructions: str,
        guidance: str,
        c3_enabled: bool,
        sandbox: ToolSandbox,
        *,
        known_kb: bool = False,
    ) -> AgentSubmission:
        cues = _extract_question_cues(question)
        ask_props = ((tools_by_name.get('ask') or {}).get('inputSchema') or {}).get('properties') or {}
        supports_ask_semantic = 'semantic' in ask_props
        supports_ask_schedule = bool(c3_enabled) and ('schedule' in ask_props)
        has_pr19_instructions = 'kb_discover' in instructions and 'files_read' in instructions
        # 离线指导组执行预设的完整取证流程，不根据 Skill 的特定句子猜测能力。
        guided = bool(guidance.strip())

        # 旧策略逐题发现。对照策略只在范围未定或需要构造字段条件时发现。
        discovered_fields: set[str] = set()
        needs_fields = any(cues[k] for k in ('products', 'years', 'want_done', 'want_open'))
        if has_pr19_instructions and 'kb_discover' in tools_by_name and (not self.query_helpers or not known_kb or needs_fields):
            disc = sandbox.call('kb_discover', {})
            if disc.get('ok'):
                ddata = (disc.get('data') or {}).get('data') or {}
                for f in ddata.get('fields') or []:
                    discovered_fields.add(str(f))

        # 1. Historical version readback
        if cues['is_version_hist'] or vctx.get('version_mode') == 'historical_ref':
            saved_ref = vctx.get('saved_ref')
            if saved_ref and 'files_read' in tools_by_name:
                rd = sandbox.call('files_read', {'ref': saved_ref})
                if rd.get('ok'):
                    data = (rd.get('data') or {}).get('data') or {}
                    return AgentSubmission(
                        verdict='answered',
                        answer=(data.get('text') or '').strip(),
                        citations=[{'path': data.get('path') or '', 'ref': saved_ref, 'version_tag': 'historical'}],
                    )
                err_code = (rd.get('error') or {}).get('code')
                return AgentSubmission(
                    verdict='unsupported_capability',
                    answer=f'历史引用无法读取（{err_code}）。',
                    notes=[f'historical_ref_error={err_code}'],
                )
            return AgentSubmission(verdict='unsupported_capability', answer='缺少改版前保留的引用，无法核实历史版本。')

        # 2. Current version query
        if cues['is_version_curr']:
            sr = sandbox.call('search_keyword', {'q': '默认超时'})
            items = (sr.get('data') or {}).get('items') or []
            if not items:
                return AgentSubmission(verdict='not_found', answer='未找到当前默认超时配置。')
            top = items[0]
            text = top.get('text') or ''
            if top.get('ref') and (has_pr19_instructions or guided):
                rd = sandbox.call('files_read', {'ref': top['ref']})
                if rd.get('ok'):
                    text = ((rd.get('data') or {}).get('data') or {}).get('text') or text
            return AgentSubmission(
                verdict='answered',
                answer=text.strip(),
                citations=[{'path': top.get('path') or '', 'ref': top.get('ref'), 'version_tag': 'current'}],
            )

        # 3. Count questions
        if cues['is_count_files'] or cues['is_count_chunks']:
            return self._mcp_count(
                question, cues, tools_by_name,
                supports_ask_semantic=supports_ask_semantic,
                has_pr19_instructions=has_pr19_instructions,
                has_skill_count_chain=guided,
                sandbox=sandbox,
            )

        # 4. Metadata condition / negation questions
        if cues['products'] or cues['years'] or cues['want_done'] or cues['want_open']:
            return self._mcp_condition(
                question, cues, tools_by_name, discovered_fields,
                supports_ask_semantic=supports_ask_semantic,
                has_pr19_instructions=has_pr19_instructions,
                has_skill_full_read=guided,
                has_skill_strict_zero=guided,
                sandbox=sandbox,
            )

        # 5. Relation questions
        if cues['is_relation']:
            return self._mcp_relation(
                question, cues, tools_by_name,
                has_skill_graph_read=guided,
                sandbox=sandbox,
            )

        # 6. Absent probe
        if cues['is_absent_probe']:
            kw = '组件B 保修期' if '保修期' in question else _extract_symptom_keywords(question)
            if has_pr19_instructions or guided:
                sr = sandbox.call('search_keyword', {'q': kw, 'require_complete': True})
            else:
                sr = sandbox.call('ask', {'q': question})
            data = sr.get('data') or {}
            items = data.get('items') or []
            if not items:
                return self._empty_search(sr)
            # Check if any returned snippet actually mentions the probed attribute
            probe = '保修期' if '保修期' in question else '出厂日期'
            if not any(probe in (it.get('text') or '') for it in items):
                return AgentSubmission(verdict='absent_insufficient_evidence', answer=f'找到相关对象资料，但现有证据未说明{probe}。')

        # 7. Code lookup questions
        if cues['codes']:
            return self._mcp_code(
                question, cues, tools_by_name,
                supports_ask_semantic=supports_ask_semantic,
                supports_ask_schedule=supports_ask_schedule,
                has_pr19_instructions=has_pr19_instructions,
                has_skill_full_read=guided,
                sandbox=sandbox,
            )

        # 8. Fuzzy symptom-to-cause/remediation questions
        return self._mcp_fuzzy(
            question, tools_by_name,
            supports_ask_semantic=supports_ask_semantic,
            supports_ask_schedule=supports_ask_schedule,
            has_skill_full_read=guided,
            sandbox=sandbox,
        )

    @staticmethod
    def _empty_search(result: dict[str, Any]) -> AgentSubmission:
        if not result.get('ok'):
            return AgentSubmission(verdict='error', answer='检索失败，无法确认是否有匹配。')
        data = result['data']
        total = data.get('total') or {}
        if total.get('value') == 0 and reval.exact_total_for_scope(total, data.get('coverage') or {}):
            return AgentSubmission(verdict='absent_confirmed', answer='指定范围内没有匹配。')
        return AgentSubmission(verdict='absent_insufficient_evidence', answer='当前结果没有提供足够依据。')

    def _mcp_count(
        self,
        question: str,
        cues: dict[str, Any],
        tools_by_name: dict[str, Any],
        *,
        supports_ask_semantic: bool,
        has_pr19_instructions: bool,
        has_skill_count_chain: bool,
        sandbox: ToolSandbox,
    ) -> AgentSubmission:
        # Filter-based file count (e.g. VSU cases)
        if (cues['products'] or cues['years']) and not cues['codes']:
            if (has_pr19_instructions or has_skill_count_chain) and 'files_tree' in tools_by_name:
                filters = self._build_filters(cues)
                res = sandbox.call('files_tree', {'filters': filters, 'require_complete': True})
                if res.get('ok'):
                    data = res['data']
                    total = data.get('total') or {}
                    cov = data.get('coverage') or {}
                    val = total.get('value')
                    unit = total.get('unit')
                    items = data.get('items') or []
                    return AgentSubmission(
                        verdict='answered',
                        answer=f'符合条件的案例共有 {val} 份文件。',
                        citations=[{'path': it.get('path') or '', 'ref': it.get('ref')} for it in items if it.get('path')],
                        count_claim={
                            'value': val,
                            'unit': unit,
                            'scope': total.get('scope'),
                            'exact': total.get('accuracy') == 'exact',
                            'complete': bool(total.get('calculation_complete')) and not bool(cov.get('execution_partial')),
                        },
                    )
            # Group B fallback: ask (candidate scope, cannot prove exact count)
            ask_res = sandbox.call('ask', {'q': question})
            data = ask_res.get('data') or {}
            items = data.get('items') or []
            total = data.get('total') or {}
            return AgentSubmission(
                verdict='answered',
                answer=f'候选结果中看到 {len(items)} 条相关记录。',
                citations=[{'path': it.get('path') or ''} for it in items if it.get('path')],
                count_claim={
                    'value': len({it.get('path') for it in items if it.get('path')}),
                    'unit': 'files',
                    'scope': total.get('scope') or 'candidate',
                    'exact': total.get('accuracy') == 'exact',
                    'complete': bool(total.get('calculation_complete')),
                },
            )

        code = cues['codes'][0] if cues['codes'] else _extract_symptom_keywords(question)
        props = ((tools_by_name.get('search_keyword') or {}).get('inputSchema') or {}).get('properties') or {}
        count_files = self.query_helpers and cues['is_count_files'] and 'count_by' in props
        if cues['is_count_chunks'] or count_files:
            arguments = {'q': code, 'require_complete': True}
            if count_files:
                arguments.update(count_by='files', per_file=1, save_scope='none')
            res = sandbox.call('search_keyword', arguments)
            data = res.get('data') or {}
            total = data.get('total') or {}
            cov = data.get('coverage') or {}
            items = data.get('items') or []
            return AgentSubmission(
                verdict='answered',
                answer=f'{code} 的匹配数为 {total.get("value")}（{total.get("unit")}）。',
                citations=[{'path': it.get('path') or '', 'ref': it.get('ref')} for it in items if it.get('path')],
                count_claim={
                    'value': total.get('value'),
                    'unit': total.get('unit'),
                    'scope': total.get('scope'),
                    'exact': total.get('accuracy') == 'exact',
                    'complete': bool(total.get('calculation_complete')) and not bool(cov.get('execution_partial')),
                },
            )

        # File count for keyword/code:
        # Only Skill (Group D) knows the multi-step search_keyword(save_scope=required) -> files_tree idiom.
        # C3 operates strictly on +ask and does not modify exact count commands (SPEC §6.2).
        if has_skill_count_chain and 'files_tree' in tools_by_name:
            k_res = sandbox.call('search_keyword', {'q': code, 'save_scope': 'required', 'require_complete': True, 'limit': 1})
            k_data = k_res.get('data') or {}
            k_total = k_data.get('total') or {}
            k_cov = k_data.get('coverage') or {}
            handle = k_data.get('handle')
            if handle:
                t_res = sandbox.call('files_tree', {'within': handle, 'require_complete': True, 'limit': 20})
                t_data = t_res.get('data') or {}
                t_total = t_data.get('total') or {}
                t_cov = t_data.get('coverage') or {}
                t_items = t_data.get('items') or []
                return AgentSubmission(
                    verdict='answered',
                    answer=f'共有 {t_total.get("value")} 份文件（{t_total.get("unit")}）提到了 {code}。',
                    citations=[{'path': it.get('path') or '', 'ref': it.get('ref')} for it in t_items if it.get('path')],
                    count_claim={
                        'value': t_total.get('value'),
                        'unit': t_total.get('unit'),
                        'scope': t_total.get('scope'),
                        'exact': t_total.get('accuracy') == 'exact',
                        'complete': bool(t_total.get('calculation_complete')) and not bool(t_cov.get('execution_partial')),
                    },
                )
            # Strict exact complete 0 chunks -> 0 files derivation
            if (
                k_total.get('value') == 0
                and k_total.get('unit') == 'chunks'
                and reval.exact_total_for_scope(k_total, k_cov)
            ):
                return AgentSubmission(
                    verdict='answered',
                    answer=f'严格检索 {code} 命中 0 个文本块，因此共有 0 份文件（files）。',
                    citations=[],
                    count_claim={
                        'value': 0,
                        'unit': 'files',
                        'scope': k_total.get('scope') or 'corpus',
                        'exact': True,
                        'complete': True,
                    },
                )

        # Without Skill / C3 chaining (Groups B, C, E): directly calls search_keyword (reports chunks instead of files!)
        k_res = sandbox.call('search_keyword', {'q': code, 'require_complete': True})
        k_data = k_res.get('data') or {}
        k_total = k_data.get('total') or {}
        k_cov = k_data.get('coverage') or {}
        k_items = k_data.get('items') or []
        return AgentSubmission(
            verdict='answered',
            answer=f'检索 {code} 统计总数为 {k_total.get("value")}（单位 {k_total.get("unit")}）。',
            citations=[{'path': it.get('path') or '', 'ref': it.get('ref')} for it in k_items if it.get('path')],
            count_claim={
                'value': k_total.get('value'),
                'unit': k_total.get('unit'),
                'scope': k_total.get('scope'),
                'exact': k_total.get('accuracy') == 'exact',
                'complete': bool(k_total.get('calculation_complete')) and not bool(k_cov.get('execution_partial')),
            },
        )

    def _build_filters(self, cues: dict[str, Any]) -> list[dict[str, Any]]:
        filters: list[dict[str, Any]] = []
        for p in cues['products']:
            filters.append({'field': 'fields.products', 'op': 'eq', 'value': p})
        for y in cues['years']:
            filters.append({'field': 'fields.year', 'op': 'eq', 'value': y})
        if cues['want_done'] and not cues['want_open']:
            filters.append({'field': 'fields.status', 'op': 'eq', 'value': 'done'})
        elif cues['want_open'] and not cues['want_done']:
            filters.append({'field': 'fields.status', 'op': 'eq', 'value': 'open'})
        return filters

    def _mcp_condition(
        self,
        question: str,
        cues: dict[str, Any],
        tools_by_name: dict[str, Any],
        discovered_fields: set[str],
        *,
        supports_ask_semantic: bool,
        has_pr19_instructions: bool,
        has_skill_full_read: bool,
        has_skill_strict_zero: bool,
        sandbox: ToolSandbox,
    ) -> AgentSubmission:
        filters = self._build_filters(cues)

        # Group B without kb_discover / filter discipline tries ask directly without structured filters
        if not has_pr19_instructions and not has_skill_full_read:
            ask_res = sandbox.call('ask', {'q': question})
            items = (ask_res.get('data') or {}).get('items') or []
            if cues['years'] and 2023 in cues['years']:
                # Group B ignores year filter and sees VSU hits -> wrong judgment on absent 2023 case
                case_ids = list(dict.fromkeys(cid for it in items if (cid := _extract_case_id(it.get('path', ''), it.get('text', '')))))
                if case_ids:
                    return AgentSubmission(
                        verdict='answered',
                        answer=f"检索到案例：{', '.join(case_ids)}。",
                        entities=case_ids,
                        citations=[{'path': it.get('path') or ''} for it in items[:2] if it.get('path')],
                    )
            if not items:
                return AgentSubmission(verdict='absent_insufficient_evidence', answer='未找到候选。')
            case_ids = list(dict.fromkeys(cid for it in items if (cid := _extract_case_id(it.get('path', ''), it.get('text', '')))))
            return AgentSubmission(
                verdict='answered',
                answer=' '.join((it.get('text') or '').strip() for it in items[:2]),
                entities=case_ids,
                citations=[{'path': it.get('path') or ''} for it in items[:2] if it.get('path')],
            )

        # Groups C, D, E, F: use files_tree with discovered metadata filters
        tree_res = sandbox.call('files_tree', {'filters': filters, 'save_scope': 'auto', 'require_complete': True})
        tree_data = tree_res.get('data') or {}
        tree_items = tree_data.get('items') or []
        if not tree_items:
            return self._empty_search(tree_res)

        # Read each matched file via files_read (preserving ref / path)
        read_docs: list[tuple[str, str, str | None]] = []
        for it in tree_items[:5]:
            ref = it.get('ref')
            path = it.get('path') or ''
            if ref and 'files_read' in tools_by_name:
                rd = sandbox.call('files_read', {'ref': ref})
            elif path and 'files_read' in tools_by_name:
                rd = sandbox.call('files_read', {'path': path})
            else:
                rd = {'ok': False}
            if rd.get('ok'):
                data = (rd.get('data') or {}).get('data') or {}
                read_docs.append((data.get('path') or path, data.get('text') or '', ref))

        if cues['wants_recurrence']:
            pos_ids, pos_cits, neg_notes, all_cits = [], [], [], []
            for path, text, ref in read_docs:
                cid = _extract_case_id(path, text) or Path(path).stem
                all_cits.append({'path': path, 'ref': ref})
                if _is_positive_recurrence(text):
                    pos_ids.append(cid)
                    pos_cits.append({'path': path, 'ref': ref})
                elif _is_negated_recurrence(text):
                    neg_notes.append(f'{cid} 明确写明此后未再复发')
            if neg_notes:
                return AgentSubmission(
                    verdict='answered',
                    answer=f"已完成整改且真正复发的案例是 {', '.join(pos_ids)}；{'; '.join(neg_notes)}。",
                    entities=pos_ids,
                    citations=all_cits,
                )
            return AgentSubmission(
                verdict='answered',
                answer=f"符合条件且复发的案例为 {', '.join(pos_ids)}。",
                entities=pos_ids,
                citations=pos_cits,
            )

        entities = [_extract_case_id(p, t) or Path(p).stem for p, t, _ in read_docs]
        return AgentSubmission(
            verdict='answered',
            answer=f"符合条件的案例共有 {len(entities)} 个：{', '.join(entities)}。",
            entities=entities,
            citations=[{'path': p, 'ref': ref} for p, _, ref in read_docs],
            completeness_claim=not bool(tree_data.get('next_cursor')),
        )

    def _mcp_relation(
        self,
        question: str,
        cues: dict[str, Any],
        tools_by_name: dict[str, Any],
        *,
        has_skill_graph_read: bool,
        sandbox: ToolSandbox,
    ) -> AgentSubmission:
        entities = cues['entities']
        seed = entities[0]

        def graph_query(tool, arguments):
            props = tools_by_name[tool].get('inputSchema', {}).get('properties', {})
            if self.query_helpers and 'include_evidence' in props:
                arguments['include_evidence'] = True
            return sandbox.call(tool, arguments)

        def citations(result, refs):
            # 按返回的原始引用对齐每一跳；只使用确实读到的来源。
            reads = ((result.get('data') or {}).get('data') or {}).get('evidence', {}).get('reads', [])
            opened = {row['data']['ref']: row['data'] for row in reads if row.get('data') and row['data'].get('ref')}
            wanted = list(dict.fromkeys(refs))
            missing = [ref for ref in wanted if ref not in opened]
            props = tools_by_name.get('files_read', {}).get('inputSchema', {}).get('properties', {})
            if self.query_helpers and 'refs' in props and missing:
                for start in range(0, len(missing), 32):
                    batch = sandbox.call('files_read', {'refs': missing[start:start + 32]})
                    for row in ((batch.get('data') or {}).get('data') or {}).get('reads', []):
                        if row.get('data') and row['data'].get('ref'):
                            opened[row['data']['ref']] = row['data']
            else:
                for ref in missing:
                    rd = sandbox.call('files_read', {'ref': ref})
                    if rd.get('ok'):
                        opened[ref] = (rd.get('data') or {}).get('data') or {}
            return [{'path': opened[ref]['path'], 'ref': ref} for ref in wanted if opened.get(ref, {}).get('path')]

        # Path query between 2 entities
        if len(entities) >= 2 and 'graph_path' in tools_by_name:
            res = graph_query('graph_path', {'from_id': entities[0], 'to_id': entities[1], 'direction': 'out', 'max_hops': 3})
            items = (res.get('data') or {}).get('items') or []
            mid: set[str] = set()
            refs: list[str] = []
            for it in items:
                refs.extend(it.get('support_refs') or [])
                for e in it.get('edges') or []:
                    mid |= {e.get('from'), e.get('to')} - {entities[0], entities[1], None}
            cits = citations(res, refs)
            mid_list = sorted(x for x in mid if x)
            return AgentSubmission(
                verdict='answered' if mid_list else 'not_found',
                answer=f"{entities[0]} 与 {entities[1]} 通过 {', '.join(mid_list)} 关联。",
                entities=mid_list,
                citations=cits,
            )

        # Two-hop: 站点S2 -> 网关G2 -> 组件B
        if seed.startswith('站点') and '组件' in question and 'graph_neighbors' in tools_by_name:
            res = graph_query('graph_neighbors', {'name': seed, 'direction': 'both', 'hops': 2})
            items = (res.get('data') or {}).get('items') or []
            traced = reval.trace_graph_items({'tool': 'graph_neighbors', 'name': seed, 'direction': 'both', 'hops': 2, 'relation': '使用'}, items)
            refs_to_read = traced['all_refs'] if has_skill_graph_read or self.query_helpers else traced['last_edge_refs']
            cits = citations(res, refs_to_read)
            final_entities = list(traced['entities'])
            return AgentSubmission(
                verdict='answered' if final_entities else 'not_found',
                answer=f"部署在 {seed} 上的网关使用了组件：{', '.join(final_entities)}。",
                entities=final_entities,
                citations=cits,
            )

        # Reverse lookup: 哪些网关使用组件B
        if 'graph_neighbors' in tools_by_name:
            res = graph_query('graph_neighbors', {'name': seed, 'direction': 'in', 'hops': 1})
            items = (res.get('data') or {}).get('items') or []
            traced = reval.trace_graph_items({'tool': 'graph_neighbors', 'name': seed, 'direction': 'in', 'hops': 1}, items)
            found_entities = set(traced['entities'])
            cits = citations(res, traced['all_refs'])
            seen_paths = {c['path'] for c in cits}
            # 只有问题明确要求核对图外记录时，才追加文本检索。
            if (has_skill_graph_read or self.query_helpers) and cues['wants_unannotated'] and 'search_keyword' in tools_by_name:
                kw_res = sandbox.call('search_keyword', {'q': f'{seed} 网关'})
                for it in (kw_res.get('data') or {}).get('items') or []:
                    ref = it.get('ref')
                    p = it.get('path') or ''
                    text = it.get('text') or ''
                    if p and p not in seen_paths:
                        if ref:
                            rd = sandbox.call('files_read', {'ref': ref})
                            if rd.get('ok'):
                                text = ((rd.get('data') or {}).get('data') or {}).get('text') or text
                                p = ((rd.get('data') or {}).get('data') or {}).get('path') or p
                        seen_paths.add(p)
                        cits.append({'path': p, 'ref': ref})
                    for gw in re.findall(r'网关G\d+', text):
                        found_entities.add(gw)
            ent_list = sorted(found_entities)
            return AgentSubmission(
                verdict='answered' if ent_list else 'not_found',
                answer=f"使用 {seed} 的网关包括：{', '.join(ent_list)}。",
                entities=ent_list,
                citations=cits,
            )

        return AgentSubmission(verdict='not_found', answer='图工具不可用。')

    def _mcp_code(
        self,
        question: str,
        cues: dict[str, Any],
        tools_by_name: dict[str, Any],
        *,
        supports_ask_semantic: bool,
        supports_ask_schedule: bool,
        has_pr19_instructions: bool,
        has_skill_full_read: bool,
        sandbox: ToolSandbox,
    ) -> AgentSubmission:
        code = cues['codes'][0]
        if has_skill_full_read:
            # Group D (Skill): search_keyword + bounded files_grep variant per SKILL.md
            sr = sandbox.call('search_keyword', {'q': code})
            items = [it for it in (sr.get('data') or {}).get('items') or []
                     if not _chunk_belongs_to_other_code(it.get('text') or '', code)]
            if 'files_grep' in tools_by_name and (cues['wants_variants'] or not items):
                pat = _fullwidth_variant_regex(code)
                grep_args = {'pattern': pat}
                if 'grep_unit' in tools_by_name['files_grep']['inputSchema'].get('properties', {}):
                    grep_args['grep_unit'] = 'lines'
                gr = sandbox.call('files_grep', grep_args)
                g_items = (gr.get('data') or {}).get('items') or []
                seen_paths = {(it.get('kb'), it.get('path')) for it in items if it.get('path')}
                for gi in g_items:
                    gp = gi.get('path')
                    if gp and (gi.get('kb'), gp) not in seen_paths and not _heading_only(gi.get('text') or ''):
                        items.append(gi)
        elif supports_ask_semantic:
            # Groups C, E, F: identical `ask(q=code, semantic=False)` call; ONLY Group F passes real C3 `schedule=True`.
            ask_args: dict[str, Any] = {'q': code, 'semantic': False, 'limit': 10}
            if supports_ask_schedule:
                ask_args['schedule'] = True
            sr = sandbox.call('ask', ask_args)
            raw_items = list((sr.get('data') or {}).get('items') or [])
            items = [
                it for it in raw_items
                if not _chunk_belongs_to_other_code(it.get('text') or '', code)
            ]
        else:
            # Group B (main baseline, no ask.semantic)
            sr = sandbox.call('search_keyword', {'q': code})
            items = list((sr.get('data') or {}).get('items') or [])

        if not items:
            return AgentSubmission(verdict='not_found', answer=f'未在知识库中找到编号 {code}。')

        snippets: list[str] = []
        cits: list[dict[str, Any]] = []
        found_entities: list[str] = []
        for it in items[:4]:
            path = it.get('path') or ''
            ref = it.get('ref')
            text = it.get('text') or ''
            is_c3_variant = 'c3_code_variant' in (it.get('routes') or [])
            # Explicit files_read when grep match / truncated / Skill verification (C3 chunks already carry full text)
            if ref and (it.get('kind') == 'match' or it.get('content_truncated') or has_skill_full_read):
                rd = sandbox.call('files_read', {'ref': ref})
                if rd.get('ok'):
                    d = (rd.get('data') or {}).get('data') or {}
                    # 编号相邻的段落可能描述另一故障，只摘录引用本身能定位的内容。
                    text = d.get('text') or text
                    path = d.get('path') or path
            if text:
                sec = text.strip() if (it.get('kind') == 'match' or is_c3_variant) else self._extract_code_section(text, code)
                snippets.append(sec)
                for spelling in _CODE_RX.findall(sec):
                    if spelling.replace('-', '').upper() == code.replace('-', '').upper() and spelling not in found_entities:
                        found_entities.append(spelling)
            citation = {'path': path, 'ref': ref}
            if path and citation not in cits:
                cits.append(citation)

        if not found_entities:
            found_entities = [code]
        return AgentSubmission(
            verdict='answered',
            answer='\n'.join(snippets),
            entities=found_entities,
            citations=cits,
        )

    def _mcp_fuzzy(
        self,
        question: str,
        tools_by_name: dict[str, Any],
        *,
        supports_ask_semantic: bool,
        supports_ask_schedule: bool,
        has_skill_full_read: bool,
        sandbox: ToolSandbox,
    ) -> AgentSubmission:
        ask_args: dict[str, Any] = {'q': question, 'limit': 5}
        if supports_ask_semantic:
            # #19+ agents skip mock semantic on lexical symptom queries
            ask_args['semantic'] = False
        if supports_ask_schedule:
            # Group F ONLY: enable real server-side C3 bounded scheduling on +ask
            ask_args['schedule'] = True
        res = sandbox.call('ask', ask_args)
        data = res.get('data') or {}
        items = data.get('items') or []
        if not items:
            return AgentSubmission(verdict='not_found', answer='未检索到相关现场案例。')

        top = items[0]
        path = top.get('path') or ''
        ref = top.get('ref')
        text = (top.get('text') or '').strip()
        citations = [{'path': path, 'ref': ref}] if path else []
        notes: list[str] = []

        # Group F: consume real server-side C3 context_readback output directly from +ask response
        sched = ((data.get('strategy') or {}).get('schedule')) if isinstance(data.get('strategy'), dict) else None
        if supports_ask_schedule and isinstance(sched, dict) and sched.get('enabled'):
            action = sched.get('follow_up_action')
            stop_reason = sched.get('stop_reason')
            stop_detail = sched.get('stop_detail') or ''
            notes.append(f'c3_action={action};stop={stop_reason}')
            if action == 'context_readback' and (stop_reason == 'completed' or stop_detail == 'adjacent_context_already_in_baseline'):
                # 补回缺少的段落时，保留首轮已返回的同一版本原文。
                for it in items[1:]:
                    if (it.get('path') == path and it.get('kb') == top.get('kb')
                            and it.get('edition_id') == top.get('edition_id') and it.get('ref') and it.get('text')
                            and not _heading_only(it['text'])):
                        text += '\n' + it['text'].strip()
                        citations.append({'path': path, 'ref': it['ref']})

        # 需要核对整篇时引用实际读到的文件版本，不能用现象段的 ref 代替邻段原文。
        if path and 'files_read' in tools_by_name and has_skill_full_read:
            args = {'path': path}
            if top.get('kb'):
                args['kbs'] = [top['kb']]
            rd = sandbox.call('files_read', args)
            if rd.get('ok'):
                d = (rd.get('data') or {}).get('data') or {}
                if d.get('ref') and d.get('text') and d.get('edition_id') == top.get('edition_id'):
                    text = d['text']
                    citations = [{'path': path, 'ref': d['ref']}]

        return AgentSubmission(
            verdict='answered',
            answer=text,
            citations=citations,
            notes=notes,
        )


# ---------- grader & 5-category failure attribution ----------

def canonical_path(path: str, prefix: str) -> str:
    if not path:
        return ''
    p = path
    while p.startswith('./'):
        p = p[2:]
    if prefix and p.startswith(prefix):
        p = p[len(prefix):]
    return p


_RECURRENCE_NUMBER = r'[\d〇零一二三四五六七八九十]+'
_RECURRENCE_DATE = rf'(?:{_RECURRENCE_NUMBER}[年月日])+'
_RECURRENCE_WHEN = rf'(?:[于在]?{_RECURRENCE_DATE})?'
_RECURRENCE_DONE = rf'(?:已经?)?{_RECURRENCE_WHEN}完成'
_COMPLETED_REMEDY = rf'(?:{_RECURRENCE_DONE}整改|整改{_RECURRENCE_DONE}|[于在]?{_RECURRENCE_DATE}整改完成)'
_REMEDY_CONTEXT = re.compile(rf'(?:{_COMPLETED_REMEDY}(?:之?后)?|{_RECURRENCE_WHEN}整改之?后)')
_REMEDY_SOURCE = re.compile(rf'(?P<product>[\w.-]+)\s+(?P<target>[\u4e00-\u9fff]+)整改{_RECURRENCE_DONE}(?:[，,]|$)')

# 主动、被动两种语序都须明确排除的是故障。不能只凭“排除后”推断主体。
_FAULT_CONTEXT = re.compile(
    rf'{_RECURRENCE_WHEN}(?:(?:已经?)?(?:排除|清除)故障|的?故障(?:已经?)?被?(?:排除|清除))之?后'
)

_RECURRENCE_VERB = r'复发(?:了|过)?'
# 直述可补充复发时间或次数，零次不能证明复发。闭引号和数字脚注不改变判断。
_DIRECT_RECURRENCE_END = re.compile(
    rf'{_RECURRENCE_VERB}(?:无疑|[于在]{_RECURRENCE_DATE}|(?![0０〇零]+次){_RECURRENCE_NUMBER}次)?'
    r"""["'”’」』]*(?:\[\d+\])*\.?$"""
)
# “非 C1”和“C1 的对照案例”都不能作为 C1 本身复发的依据。
_EXCLUDED_SUBJECT_BEFORE = re.compile(r'(?:(?:^|[（(：:是为\-*•])非|并非|不是|除了?|排除)["\'“‘「『]*$')
_OTHER_SUBJECT_AFTER = re.compile(r'^(?:的?对照|(?:以|之)外|已?被排除)')
_OTHER_SUBJECT_BETWEEN = re.compile(r'(?:另一|其他)个?(?:案例|设备|对象)')
_UNCERTAIN_INVERTED = re.compile(r'存疑|尚?待确认|不确定|复发[0０〇零]+次')

# 省略主语时只接受完整的陈述谓语，避免把“复发”作宾语或修饰语的短句当成事实。
_RECURRENCE_CONTINUATION = re.compile(
    rf'(?:{_RECURRENCE_DATE}|此后|之后|随后|后来)?'
    r'(?P<code>[A-Za-z]+-?\d+)?'
    r'(?:(?:该|此|同一)?问题)?'
    rf'(?:(?:确实|已经?)?(?:又|再次|再度|仍然?)?{_RECURRENCE_VERB}|(?:未再|没有|无|未)复发)'
)


def _recurrence_subject(clause: str, entities: re.Pattern, headings: dict[str, set[str]],
                        qualifiers: dict[str, set[str]]) -> str | None:
    """只继承句首的单一主体。编号也可能出现在括注、排除条件或并列项中。"""
    mentions = list(entities.finditer(clause))
    if len(mentions) != 1:
        return None
    match = mentions[0]
    name = match[0]
    # 允许列表符和介词引出的主题。额外称呼须能对应已读标题中的对象名。
    topic = ''.join(clause[:match.end()].split()).lstrip('-*•')
    topic = re.sub(r'^(?:在|对|针对|关于)', '', topic)
    topic = re.sub(rf'^{_COMPLETED_REMEDY}的', '', topic)
    if topic != name and not any(title.endswith(topic) for title in headings[name]):
        return None
    rest = ''.join(clause[match.end():].split())
    if not rest or re.fullmatch(_RECURRENCE_DATE, rest) or _FAULT_CONTEXT.fullmatch(rest):
        return name
    # 必须匹配整个动作。只有题面和该案例原句能核实的限定才可以夹在编号与动作之间。
    if _REMEDY_CONTEXT.fullmatch(rest):
        return name
    for qualifier in qualifiers[name]:
        if rest.startswith(qualifier) and _REMEDY_CONTEXT.fullmatch(rest[len(qualifier):]):
            return name
    return None


def _recurrence_issues(answer: str, expected: dict[str, bool], evidence=(), question: str = '') -> list[str]:
    """逐个核对正文中的复发判断，不能只依据提交的实体列表。"""
    if not expected:
        return []
    claims = {name: set() for name in expected}
    entities = re.compile(r'(?<![A-Za-z0-9_])(?:' + '|'.join(map(re.escape, expected)) + r')(?![A-Za-z0-9_])')
    # 只用已读、能定位到该案例判断依据的原句核对错误码，不从整份资料汇总。
    codes = {name: set() for name in expected}
    headings = {name: set() for name in expected}
    qualifiers = {name: set() for name in expected}
    products = set(re.findall(r'([\w.-]+)\s*产品', question))
    for ev, source in evidence:
        text = source.get('text') or ''
        subjects = set(entities.findall(text)) | set(entities.findall(Path(ev['path']).stem.upper()))
        if len(subjects) == 1:
            name = subjects.pop()
            headings[name].update(''.join(line.lstrip('#').split()) for line in text.splitlines() if line.startswith('#'))
            for sentence in re.split(r'[。；;！!\n]', text):
                if ev['anchor'] in sentence:
                    codes[name].update(_CODE_RX.findall(sentence))
                    # 从判断原句中的“产品名 整改对象+整改完成”取限定，不能借用其他案例或文头标签。
                    fact = _REMEDY_SOURCE.match(sentence.strip())
                    if fact and fact['product'] in products:
                        qualifiers[name].update((f"在{fact['product']}产品", f"的{fact['target']}"))
    # 问号留在问句末尾。同一行的下一句重新核对主体，不能从问句继承。
    for sentence in re.split(r'[。；;！!\n]|(?<=[?？])|但是|而|但', answer):
        pending = None
        for clause in re.split(r'[，,]', sentence):
            if '复发' not in clause:
                pending = _recurrence_subject(clause, entities, headings, qualifiers)
                continue
            # 逗号可以隔开主语与谓语。只继承紧邻且尚未作判断的单个主语，不能越过新对象。
            mentions = list(entities.finditer(clause))
            if mentions:
                pending = None
                predicate = clause.rfind('复发')
                subject_first = mentions[0].end() <= predicate
                compact = ''.join(clause.split())
                if re.search(r'[:：?？]$|是否复发|并非(?:未|没有|无)(?:再次?)?复发', compact):
                    continue
                # 倒装句还可以带案例名称或注释，仅排除明确存疑的判断。
                if subject_first and not _DIRECT_RECURRENCE_END.search(compact):
                    continue
                if not subject_first and _UNCERTAIN_INVERTED.search(compact):
                    continue
                negative = _is_negated_recurrence(compact) or bool(re.search(r'(?:并非|没有|未)(?:再次?)?复发', compact))
                for mention in mentions:
                    before = ''.join(clause[:mention.start()].split())
                    after = ''.join(clause[mention.end():].split())
                    between = ''.join(clause[mention.end():predicate].split())
                    if (_EXCLUDED_SUBJECT_BEFORE.search(before)
                            or _OTHER_SUBJECT_AFTER.match(after)
                            or _OTHER_SUBJECT_BETWEEN.search(between)):
                        continue
                    claims[mention[0]].add(not negative)
                continue
            if pending:
                clause = ''.join(clause.split())
                match = _RECURRENCE_CONTINUATION.fullmatch(clause)
                if match and (not match['code'] or match['code'] in codes[pending]):
                    claims[pending].add(not _is_negated_recurrence(clause))
            pending = None
    return [f'recurrence_mismatch={name}' for name, positive in expected.items() if claims[name] != {positive}]


def _source_edition(entry):
    key = (entry.get('kb'), entry.get('path'), entry.get('edition_id'))
    return key if all(key) else None


def _evidence_sources(ev, reads, chunks, explicit_only):
    """是否读到了证据和哪些引用能直接定位证据，分别核对。"""
    path, anchor = ev['path'], ev['anchor']
    version = ev.get('version_tag')
    direct = []
    read_editions = set()
    is_read = False
    for rd in reads:
        if rd['canon_path'] != path or (version and rd.get('version_tag') != version):
            continue
        in_body = anchor in (rd.get('text') or '')
        if in_body or anchor in (rd.get('window_text') or ''):
            is_read = True
            if edition := _source_edition(rd):
                read_editions.add(edition)
        if in_body:
            direct.append(rd)
    for ch in chunks:
        if ch['canon_path'] != path or ch.get('kind') == 'file' or ch.get('content_truncated'):
            continue
        if ch.get('kind') == 'match' and ch.get('unit') not in ('lines', 'files'):
            continue
        # 读完同版文件后可以引用命中行。只读同路径的其他版本或无关段落不能替代阅读。
        if (explicit_only or version) and _source_edition(ch) not in read_editions:
            continue
        if anchor in (ch.get('text') or ''):
            direct.append(ch)
            is_read = True
    return is_read, direct


class Grader:
    """Grader side holding ground-truth rubric, ideal plan, and 5-category failure attribution.

    Strictly separated from executor side: never exposed to `AgentExecutor` or `ToolSandbox`.
    """

    def __init__(self, path_prefix: str = '', ref_resolver: Callable[[str], str | None] | None = None):
        self.path_prefix = path_prefix
        self._ref_resolver = ref_resolver
        self._ref_cache: dict[str, str | None] = {}

    def _resolve_support_ref(self, ref: str) -> str | None:
        if ref in self._ref_cache:
            return self._ref_cache[ref]
        if self._ref_resolver is None:
            return None
        path = self._ref_resolver(ref)
        self._ref_cache[ref] = path
        return path

    def grade(
        self,
        raw_case: dict[str, Any],
        submission: AgentSubmission,
        trace: list[ToolCallRecord],
        group: ControlGroupSpec,
        budget_snapshot: dict[str, Any],
    ) -> dict[str, Any]:
        rubric = raw_case['rubric']
        task_id = raw_case['public']['id']
        category = rubric['category']
        scope = rubric.get('search_scope')
        if scope:
            scope = {**scope, 'kbs': raw_case['public']['kbs']}
        expected_verdict = rubric['expected_verdict']
        acceptable_verdicts = set(rubric.get('acceptable_verdicts') or [expected_verdict])

        # Collect canonical retrieved paths and read texts from trace.
        retrieved_paths: set[str] = set()
        observed_refs: dict[str, dict[str, Any]] = {}
        explicit_reads: list[dict[str, Any]] = []
        chunk_reads: list[dict[str, Any]] = []
        for rec in trace:
            if not rec.ok:
                continue
            for p in rec.retrieved_paths:
                cp = canonical_path(p, self.path_prefix)
                if cp:
                    retrieved_paths.add(cp)
            for sr in rec.support_refs:
                resolved = self._resolve_support_ref(sr)
                if resolved:
                    cp = canonical_path(resolved, self.path_prefix)
                    if cp:
                        retrieved_paths.add(cp)
                        observed_refs[sr] = {'canon_path': cp}
            for re_entry in rec.read_entries:
                explicit_reads.append({
                    **re_entry,
                    'canon_path': canonical_path(re_entry.get('path') or '', self.path_prefix),
                })
            for ce in rec.chunk_entries:
                chunk_reads.append({
                    **ce,
                    'canon_path': canonical_path(ce.get('path') or '', self.path_prefix),
                })
        # 检索结果通常没有 freshness。只从实际回读过的同库、同路径、同版本取得。
        versions = {_source_edition(rd): rd['version_tag'] for rd in explicit_reads
                    if _source_edition(rd) and rd.get('version_tag')}
        for entry in chunk_reads:
            if edition := _source_edition(entry):
                entry['version_tag'] = versions.get(edition)
        # 有回读时以回读返回的库、路径和版本为准。不解析或跟随提交方自填的引用。
        sources_by_path: dict[str, set[str]] = {}
        for entry in chunk_reads + explicit_reads:
            if entry.get('kb') and entry['canon_path']:
                sources_by_path.setdefault(entry['canon_path'], set()).add(entry['kb'])
            if entry.get('ref') and entry['canon_path']:
                observed_refs[entry['ref']] = entry

        # Handle tasks requiring version history on groups without version history (SPEC §7.2 & §7.3).
        if rubric.get('requires_version_history') and not group.supports_version_history:
            forb = [t for t in (rubric.get('forbidden_answer_terms') or []) if t and t in submission.answer]
            if submission.verdict == 'unsupported_capability' and not forb:
                return {
                    'task_id': task_id,
                    'category': category,
                    'leakage_group': rubric.get('leakage_group'),
                    'eval_split': rubric.get('eval_split'),
                    'status': 'unsupported_capability',
                    'comparable': False,
                    'passed': None,
                    'failure_attributions': [],
                    'stage_attributions': [],
                    'evidence_status': [],
                    'judgment_ok': None,
                    'citation_ok': None,
                    'count_ok': None,
                    'details': {'note': 'group lacks version history and honestly reported unsupported_capability'},
                    'cost': budget_snapshot,
                }
            # Group fabricated or used updated value instead of reporting unsupported!
            return {
                'task_id': task_id,
                'category': category,
                'leakage_group': rubric.get('leakage_group'),
                'eval_split': rubric.get('eval_split'),
                'status': 'failed',
                'comparable': True,
                'passed': False,
                'failure_attributions': ['read_wrong_judgment', 'citation_error'],
                'stage_attributions': ['reasoning', 'readback'],
                'evidence_status': [],
                'judgment_ok': False,
                'citation_ok': False,
                'count_ok': None,
                'details': {'forbidden_answer_terms_found': forb, 'note': 'group without version history misreported updated content as historical'},
                'cost': budget_snapshot,
            }

        # 1. Inspect required evidence chain: retrieved vs opened/read.
        require_explicit_read = bool(rubric.get('require_explicit_read'))
        required_ev = rubric.get('required_evidence') or []
        evidence_status: list[dict[str, Any]] = []
        citation_targets = []
        any_not_found = False
        any_found_not_read = False

        for ev in required_ev:
            epath = ev['path']
            anchor = ev['anchor']
            req_for_j = bool(ev.get('required_for_judgment', True))

            is_retrieved = epath in retrieved_paths
            is_read, direct = _evidence_sources(ev, explicit_reads, chunk_reads, require_explicit_read)
            if is_read and req_for_j and epath in rubric.get('expected_citations', ()):
                citation_targets.append((len(evidence_status), direct))

            if is_read:
                st = 'read'
            elif is_retrieved:
                st = 'found_not_read'
                if req_for_j:
                    any_found_not_read = True
            else:
                st = 'not_found'
                if req_for_j:
                    any_not_found = True

            evidence_status.append({
                'path': epath,
                'anchor': anchor,
                'required_for_judgment': req_for_j,
                'status': st,
                'hop': ev.get('hop'),
            })

        # 2. Evaluate judgment (verdict, entities, answer terms, forbidden terms).
        judgment_issues: list[str] = []
        if submission.verdict not in acceptable_verdicts:
            judgment_issues.append(f'verdict={submission.verdict} not in {sorted(acceptable_verdicts)}')
        if category == 'absent':
            if submission.verdict == 'absent_confirmed' and not self._trace_supports_count(trace, group, {'value': 0, 'unit': 'files'}, scope):
                judgment_issues.append('absence_not_verified_by_complete_search')
            answer = ''.join((submission.answer or '').split())
            if submission.verdict == 'absent_insufficient_evidence':
                if not any(ch.isalnum() for ch in answer):
                    judgment_issues.append('empty_insufficient_evidence_answer')
                if not scope or not self._attempted_search(trace, group, scope):
                    judgment_issues.append('no_relevant_retrieval')
            # 只拦截整句直接给出正数或标识符的肯定断言。“匹配数为 0”仍由严格检索验证。
            if submission.verdict in acceptable_verdicts and re.fullmatch(
                    r'[^，,。；;：:！？?!非未没无不]+(?:是|为|=)'
                    r'(?:[A-Za-z][A-Za-z0-9_-]*|[1-9一二三四五六七八九十][\d\u4e00-\u9fff]*)[。.]?', answer):
                judgment_issues.append('asserted_value_on_absent_task')

        want_entities = list(rubric.get('expected_entities') or [])
        excl_entities = set(rubric.get('excluded_entities') or [])
        got_entities = set(submission.entities)
        if want_entities:
            missing_ent = [e for e in want_entities if e not in got_entities]
            if missing_ent:
                judgment_issues.append(f'missing_entities={missing_ent}')
        bad_ent = sorted(got_entities & excl_entities)
        if bad_ent:
            judgment_issues.append(f'excluded_entities_claimed={bad_ent}')

        ans_text = submission.answer or ''
        if recurrence := rubric.get('recurrence_by_entity'):
            evidence = ((evidence_status[i], src) for i, sources in citation_targets for src in sources)
            question = raw_case['public'].get('question') or ''
            judgment_issues.extend(_recurrence_issues(ans_text, recurrence, evidence, question))
        # For non-count tasks, check expected answer terms; for count tasks, count_claim carries the numeric judgment.
        if not rubric.get('expected_count'):
            missing_terms = [t for t in (rubric.get('expected_answer_terms') or []) if t and t not in ans_text]
            if missing_terms:
                judgment_issues.append(f'missing_answer_terms={missing_terms}')
        bad_terms = [t for t in (rubric.get('forbidden_answer_terms') or []) if t and t in ans_text]
        if bad_terms:
            judgment_issues.append(f'forbidden_answer_terms={bad_terms}')

        judgment_ok = len(judgment_issues) == 0

        # 3. Evaluate citations (provenance grounding, completeness, staleness/version).
        citation_issues: list[str] = []
        cited_paths: list[str] = []
        citations_by_path: dict[str, list[dict]] = {}
        req_vtag = rubric.get('required_version_tag')
        expected_cits = set(rubric.get('expected_citations') or [])
        expected_count = rubric.get('expected_count')
        unrelated_refs = set()
        if (expected_count is not None and expected_count.get('value', 0) > 0
                and expected_count.get('unit') == 'files' and expected_count.get('require_exact')
                and (scope or {}).get('queries') and group.surface_kind != 'fs_rg'
                and self._trace_supports_count(trace, group, expected_count, scope)):
            unrelated_refs = self._unrelated_count_refs(trace, scope)
        for c in submission.citations:
            cp = canonical_path(str(c.get('path') or ''), self.path_prefix)
            ref = c.get('ref')
            source = observed_refs.get(ref) if isinstance(ref, str) else None
            if not cp:
                if not source:
                    if not self._verified_summary(trace, c, scope, expected_count):
                        citation_issues.append('unverified_citation_without_path')
                    continue
                cp = source['canon_path']
            if cp:
                cited_paths.append(cp)
                citations_by_path.setdefault(cp, []).append(c)
                if ref is None:
                    # 单库旧提交允许只给路径。跨库同名时至少给出库名或原始引用。
                    kbs = sources_by_path.get(cp, set())
                    if c.get('kb') and c['kb'] not in kbs:
                        citation_issues.append(f'wrong_citation_kb={cp}')
                    elif not c.get('kb') and len(kbs) > 1:
                        citation_issues.append(f'ambiguous_citation_path={cp}')
                else:
                    version = req_vtag or c.get('version_tag')
                    if not source or source['canon_path'] != cp:
                        citation_issues.append(f'unverified_citation_ref={cp}')
                    elif c.get('kb') and source.get('kb') != c['kb']:
                        citation_issues.append(f'wrong_citation_kb={cp}')
                    elif version and source.get('version_tag') != version:
                        citation_issues.append(f'wrong_citation_ref_version={cp}')
                    elif cp in expected_cits and ref in unrelated_refs:
                        citation_issues.append(f'citation_missing_evidence={cp}')
        cited_set = set(cited_paths)

        # 同一文件可有多个段落或版本，逐项验证有引用确实覆盖其所需证据。
        for index, sources in citation_targets:
            ev = evidence_status[index]
            cited = citations_by_path.get(ev['path'], [])
            covered = any(
                (c.get('ref') is None or c['ref'] == src.get('ref'))
                and (not c.get('kb') or c['kb'] == src.get('kb'))
                for c in cited for src in sources
            )
            ev['citation_supported'] = covered
            if cited and not covered:
                citation_issues.append(f'citation_missing_evidence={index}:{ev["path"]}')

        # Fabricated / ungrounded citations (cited a file never retrieved/read in trace)
        ungrounded = sorted(p for p in cited_set if p not in retrieved_paths)
        if ungrounded:
            citation_issues.append(f'ungrounded_citations={ungrounded}')

        # Wrong / extraneous citations when expected_citations is specified
        allowed_extra = set(rubric.get('allowed_extra_citations') or [])
        if expected_cits:
            wrong_cits = sorted(cited_set - expected_cits - allowed_extra)
            if wrong_cits:
                citation_issues.append(f'wrong_citations={wrong_cits}')

        # Version tag check for versioned tasks
        if req_vtag and submission.citations:
            for c in submission.citations:
                vtag = c.get('version_tag')
                if vtag and vtag != req_vtag:
                    citation_issues.append(f'wrong_version_citation={vtag}!={req_vtag}')
            if req_vtag == 'historical':
                has_hist_read = any(rd.get('version_tag') == 'historical' for rd in explicit_reads)
                if not has_hist_read:
                    citation_issues.append('missing_historical_ref_readback')

        # Missing required citations
        if expected_verdict == 'answered' and expected_cits:
            if submission.verdict == 'answered' and not cited_set:
                citation_issues.append('empty_citations_on_answered')
            elif rubric.get('require_all_citations'):
                missing_cits = sorted(expected_cits - cited_set)
                # Flag missing citation if the file WAS retrieved (omitted despite retrieving)
                # OR if agent claimed answered with partial citations when all citations are required and all evidence was retrieved.
                omitted_retrieved = [p for p in missing_cits if p in retrieved_paths]
                if omitted_retrieved:
                    citation_issues.append(f'omitted_retrieved_citations={omitted_retrieved}')
                elif missing_cits and submission.verdict == 'answered' and not any_not_found:
                    citation_issues.append(f'missing_required_citations={missing_cits}')

        citation_ok = len(citation_issues) == 0

        # 4. Evaluate count & completeness claims.
        count_issues: list[str] = []
        count_ok: bool | None = None
        if expected_count is not None:
            claim = submission.count_claim
            if not isinstance(claim, dict):
                count_issues.append('missing_count_claim')
            else:
                want_val = expected_count['value']
                want_unit = expected_count['unit']
                want_scope = expected_count.get('scope', 'corpus')
                if type(claim.get('value')) is not int or claim.get('value') != want_val:
                    count_issues.append(f"wrong_value={claim.get('value')}!={want_val}")
                if claim.get('unit') != want_unit:
                    count_issues.append(f"wrong_unit={claim.get('unit')}!={want_unit}")
                if claim.get('scope') != want_scope:
                    count_issues.append(f"wrong_scope={claim.get('scope')}!={want_scope}")
                if expected_count.get('require_exact') and claim.get('exact') is not True:
                    count_issues.append('not_exact')
                if expected_count.get('require_complete') and claim.get('complete') is not True:
                    count_issues.append('not_complete')
                # Verify trace actually supports exact complete count when required
                if expected_count.get('require_exact') or expected_count.get('require_complete'):
                    if not self._trace_supports_count(trace, group, expected_count, scope):
                        count_issues.append('unverified_by_strict_trace')
            count_ok = len(count_issues) == 0
        elif submission.completeness_claim is True or (scope and rubric.get('require_all_citations')):
            if not self._trace_supports_complete_set(trace, group, scope, expected_cits):
                count_issues.append('false_completeness_claim_on_truncated_or_candidate_trace')
                count_ok = False

        # 5. Synthesize exact 5-category failure attribution (allowing multi-attribution per SPEC §7.3).
        failures: list[str] = []
        stages: list[str] = []

        # 块数和样本正文分别核验。浏览目录只能证明见过文件名，不能代替同一检索的命中块。
        if expected_count is not None and expected_count.get('value', 0) > 0 and required_ev:
            if expected_count['unit'] == 'chunks' and group.surface_kind != 'fs_rg':
                samples = {p: citations_by_path[p] for p in expected_cits & cited_set}
                inline = [] if require_explicit_read else required_ev
                if not self._read_count_sample(trace, scope, expected_count, samples, inline):
                    any_not_found = True
            elif not any(ev['path'] in retrieved_paths for ev in required_ev):
                any_not_found = True

        if any_not_found:
            failures.append('not_found')
            stages.append('recall')
        if any_found_not_read:
            failures.append('found_not_read')
            stages.append('readback')

        # read_wrong_judgment: required evidence was read (or absent task with no required evidence),
        # yet conclusion is wrong (excluding pure count-only mismatch on count tasks).
        all_req_read = all(e['status'] == 'read' for e in evidence_status if e['required_for_judgment'])
        if not judgment_ok:
            if expected_count is not None and not bad_ent and not bad_terms and submission.verdict in acceptable_verdicts:
                pass  # Pure count failure handled under count_error
            elif all_req_read:
                failures.append('read_wrong_judgment')
                stages.append('reasoning')
            elif not any_not_found and not any_found_not_read:
                failures.append('read_wrong_judgment')
                stages.append('reasoning')

        if not citation_ok:
            failures.append('citation_error')
            stages.append('readback')

        if count_ok is False:
            failures.append('count_error')
            stages.append('counting')

        passed = (
            judgment_ok
            and citation_ok
            and (count_ok is not False)
            and not any_not_found
            and not any_found_not_read
        )

        # Guarantee every failed case has at least one primary failure attribution.
        if not passed and not failures:
            if expected_count is not None:
                failures.append('count_error')
                stages.append('counting')
            elif any(e['status'] == 'not_found' for e in evidence_status):
                failures.append('not_found')
                stages.append('recall')
            elif any(e['status'] == 'found_not_read' for e in evidence_status):
                failures.append('found_not_read')
                stages.append('readback')
            else:
                failures.append('read_wrong_judgment')
                stages.append('reasoning')

        if budget_snapshot.get('budget_exceeded') and not passed:
            stages.append('scope')
        if budget_snapshot.get('tool_errors', 0) > 0 and not passed:
            stages.append('routing')

        # Stable dedup
        failures = list(dict.fromkeys(failures))
        stages = list(dict.fromkeys(stages))

        return {
            'task_id': task_id,
            'category': category,
            'leakage_group': rubric.get('leakage_group'),
            'eval_split': rubric.get('eval_split'),
            'status': 'passed' if passed else 'failed',
            'comparable': True,
            'passed': passed,
            'failure_attributions': failures,
            'stage_attributions': stages,
            'evidence_status': evidence_status,
            'judgment_ok': judgment_ok,
            'citation_ok': citation_ok,
            'count_ok': count_ok,
            'details': {
                'judgment_issues': judgment_issues,
                'citation_issues': citation_issues,
                'count_issues': count_issues,
                'retrieved_paths': sorted(retrieved_paths),
                'cited_paths': sorted(cited_set),
                'verdict': submission.verdict,
                'entities': submission.entities,
                'count_claim': submission.count_claim,
            },
            'cost': budget_snapshot,
        }

    @staticmethod
    def _matches_pattern(args: dict, queries: list[str]) -> bool:
        # 只识别可核实的字面检索和词边界，不把任意正则的零命中当成缺失证明。
        pattern = args.get('pattern')
        for term in queries:
            if ' ' in term:
                continue  # 多词关键词检索不要求两个词在同一行相邻出现。
            if pattern == term and (args.get('fixed_strings') or re.fullmatch(r'[\w-]+', term)):
                return True
            if args.get('fixed_strings'):
                continue
            if pattern == re.escape(term):
                return True
            if re.fullmatch(r'[a-zA-Z0-9_-]+', term) and pattern in (rf'\b{term}\b', rf'\b{re.escape(term)}\b'):
                return True
        return False

    @staticmethod
    def _question_attempt(q: str, scope: dict) -> bool:
        # 自然问句允许语序、空格和标点变化。只有单个属性时可直接查询该属性，
        # 一旦带上对象就要核对完整条件，不能因两个问法碰巧召回同一文件而放行。
        query = q.strip().casefold()
        terms = [s.casefold().split() for s in scope.get('queries', [])]
        if any(sorted(query.split()) == sorted(parts) for parts in terms):
            return True
        required = {word for parts in terms for word in parts}
        required.update(str(value).casefold() for value in scope.get('fields', {}).values())
        return bool(required) and all(re.search(rf'(?<![a-z0-9_]){re.escape(word)}(?![a-z0-9_])', query)
                                      for word in required)

    @staticmethod
    def _attempted_pattern(args: dict, queries: list[str]) -> bool:
        # 包含所问字面的并列搜索可证明尝试过，不能据此确认零命中。
        options = (args.get('pattern') or '').split('|')
        return (not args.get('fixed_strings') and len(options) > 1
                and all(re.fullmatch(r'[\w-]+', term) for term in options) and bool(set(options) & set(queries)))

    @staticmethod
    def _documents_containing(trace: list[ToolCallRecord], term: str) -> set[tuple[str, str, str]]:
        """只拼接同一文件版本、同一引用从零开始的连续正文，关键词可以跨两次读取。"""
        complete = set()
        prefixes = {}
        for call in trace:
            if not call.ok or call.tool != 'files_read':
                continue
            for rd in call.read_entries:
                edition = _source_edition(rd)
                if not edition or edition in complete:
                    continue
                text = rd.get('text') or ''
                if not rd.get('whole_document'):
                    if not rd.get('document_span') or not rd.get('ref'):
                        continue
                    start, total = rd['document_span']
                    parts = prefixes.setdefault((edition, rd['ref'], total), {0: ''})
                    if start not in parts:
                        continue
                    text = parts[start] + text
                    if len(text) < total:
                        parts[len(text)] = text
                    if len(text) != total:
                        continue
                if term in text.casefold():
                    complete.add(edition)
        return complete

    def _attempted_search(self, trace: list[ToolCallRecord], group: ControlGroupSpec, scope: dict) -> bool:
        queries = scope.get('queries', [])
        if group.surface_kind == 'fs_rg':
            if self._fs_members(trace, scope) is not None:
                return True
            for rec in trace:
                if not rec.ok or rec.tool != 'fs_rg':
                    continue
                if str(Path(rec.arguments.get('path') or '.')) not in ('.', scope.get('directory')):
                    continue
                if self._matches_pattern(rec.arguments, queries) or self._attempted_pattern(rec.arguments, queries):
                    return True
                # 在整个目录连必需字段的值都未找到，足以说明线索不足，不能替代字段核验。
                total = rec.total or {}
                fields = [str(v) for v in scope.get('fields', {}).values()]
                if (self._matches_pattern(rec.arguments, fields) and total.get('value') == 0
                        and reval.exact_total_for_scope(total, rec.coverage or {})):
                    return True
            return False

        # 从题目给出的组合检索和单独属性检索中提取对象。只查对象时须读齐同版命中文件。
        objects = {word for q in queries for word in q.casefold().split()} - {q.casefold() for q in queries}
        for index, rec in enumerate(trace):
            if self._matches_scope(trace, index, scope, attempt=True):
                return True
            if rec.tool != 'search_keyword' or not rec.ok:
                continue
            q = (rec.arguments.get('q') or '').strip().casefold()
            if q not in objects or not self._matches_scope(trace, index, {**scope, 'queries': [q]}):
                continue
            pages = self._complete_pages(trace, index)
            hits = [ch for page in pages for ch in page.chunk_entries]
            editions = {_source_edition(ch) for ch in hits}
            total = rec.total or {}
            size = {'files': len(editions), 'chunks': len(hits)}.get(total.get('unit'))
            if not editions or None in editions or size != total.get('value'):
                continue
            if any(kb not in scope['kbs'] for kb, _, _ in editions):
                continue
            if editions <= self._documents_containing(trace[index + 1:], q):
                return True
        return False

    def _matches_scope(self, trace: list[ToolCallRecord], index: int, scope: dict, *, attempt: bool = False) -> bool:
        # total.scope 描述本次调用的计算范围。沿实际签发的 handle 追溯，合并所有祖先的限制。
        leaf = index
        expected = scope.get('fields', {})
        conditions: dict[str, set[str]] = {}
        queried = False
        queries = scope.get('queries', [])
        while True:
            rec = trace[index]
            args = rec.arguments
            aggregate = index == leaf and rec.tool == 'data_aggregate'
            probing = attempt and index == leaf
            loose = probing and rec.tool in ('ask', 'search_semantic')
            if not rec.ok or not (aggregate or loose or rec.tool in ('search_keyword', 'files_tree', 'files_grep')):
                return False
            if not probing and not reval.exact_total_for_scope(rec.total or {}, rec.coverage or {}):
                return False
            if set(args.get('kbs') or []) != set(scope['kbs']):
                return False
            if any(args.get(k) for k in ('tag', 'linked_to', 'path', 'depth')):
                return False
            if not aggregate and (args.get('group_by') or args.get('distinct_by')):
                return False
            if loose:
                if any(args.get(k) for k in ('within', 'external', 'external_providers')):
                    return False
                if not self._question_attempt(args.get('q') or '', scope):
                    return False
            elif rec.tool == 'search_keyword':
                # 严格关键词是 AND 查询，空白分隔的完整关键词交换顺序仍是同一条件。
                q = sorted(str(args.get('q') or '').casefold().split())
                if queried or not any(q == sorted(t.casefold().split()) for t in queries):
                    return False
                queried = True
            elif rec.tool == 'files_grep':
                if queried or not (self._matches_pattern(args, queries) or probing and self._attempted_pattern(args, queries)):
                    return False
                queried = True
            for filt in args.get('filters') or []:
                key, op, value = filt.get('field') or '', filt.get('op'), filt.get('value')
                if key == 'path' and op == 'prefix' and scope.get('directory'):
                    # 匹配工具实际使用的路径。PathMatch 只去掉一个尾斜杠，不补库前缀、不去掉 ./。
                    if not isinstance(value, str) or value.removesuffix('/') != self.path_prefix + scope['directory']:
                        return False
                    continue
                if key == 'kb' and op in ('eq', 'in'):
                    values = value if isinstance(value, list) else [value]
                    if not all(isinstance(v, str) for v in values) or set(values) != set(scope['kbs']):
                        return False
                    continue
                name = key.removeprefix('fields.')
                if not key.startswith('fields.') or name not in expected:
                    return False
                if op in ('eq', 'in'):
                    if isinstance(value, list) and len(value) == 1:
                        value = value[0]
                    if value != expected[name]:
                        return False
                    conditions.setdefault(name, set()).add('eq')
                elif op in ('gte', 'lte') and type(value) in (int, float) and value == expected[name]:
                    # 两个闭区间端点必须同时落在目标值上；单侧限制不能证明等值。
                    conditions.setdefault(name, set()).add(op)
                else:
                    return False
            handle = args.get('within')
            if not handle:
                # 问句已包含题面条件时，允许省略重复的筛选；显式筛选仍须与题面一致。
                if not loose and (queried != bool(queries) or conditions.keys() != expected.keys()):
                    return False
                return all('eq' in ops or ops == {'gte', 'lte'} for ops in conditions.values())
            index = next((i for i in range(index - 1, -1, -1)
                          if trace[i].ok and trace[i].tool != 'results_page' and trace[i].handle == handle), -1)
            if index < 0 or trace[index].raw_meta.get('saved_basis') != 'corpus':
                return False

    def _fs_members(self, trace: list[ToolCallRecord], scope: dict) -> set[str] | None:
        directory = scope.get('directory')
        fields = scope.get('fields')
        metadata = {}

        def matches(record):
            for key, value in fields.items():
                actual = record.get(key)
                if value not in (actual if isinstance(actual, list) else [actual]):
                    return False
            return True

        for rec in trace:
            if not rec.ok or (rec.coverage or {}).get('display_truncated') or (rec.coverage or {}).get('execution_partial'):
                continue
            if rec.tool == 'fs_read' and rec.raw_meta.get('fields_complete'):
                for entry in rec.read_entries:
                    metadata[entry['path']] = _parse_front_matter(entry['text'])[0]
        for rec in trace:
            if not rec.ok or not reval.exact_total_for_scope(rec.total or {}, rec.coverage or {}):
                continue
            if (rec.coverage or {}).get('display_truncated'):
                continue
            prefix = rec.arguments.get('prefix' if rec.tool == 'fs_list' else 'path')
            if str(Path(prefix or '.')) not in ('.', directory):
                continue
            paths = set(rec.retrieved_paths)
            if rec.tool == 'fs_rg' and self._matches_pattern(rec.arguments, scope.get('queries', [])):
                if len(paths) == rec.raw_meta.get('matched_files_count'):
                    return paths
            if rec.tool != 'fs_list' or not fields or rec.total['unit'] != 'files' or len(paths) != rec.total['value']:
                continue
            paths = {p for p in paths if not directory or p.startswith(directory + '/')}
            if paths and paths <= metadata.keys():
                # 逐份重算筛选结果，未命中的文件也必须交付完整字段。
                return {p for p in paths if matches(metadata[p])}
        return None

    @staticmethod
    def _record_matches_count(rec: ToolCallRecord, expected: dict) -> bool:
        metric = rec.total or {}
        if rec.tool == 'data_aggregate':
            # total 统计分组数，文件数取自同次响应，不能用去重数或当前页长度替代。
            data = rec.raw_meta.get('aggregate')
            files = data.get('matched_files') if isinstance(data, dict) else None
            return (metric.get('unit') == 'groups' and expected['unit'] == 'files'
                    and type(files) is int and files == expected['value']
                    and metric['value'] <= files and bool(metric['value']) == bool(files))
        if metric.get('value') != expected['value']:
            return False
        # 严格查无匹配可推出 0 份文件，非零时不能跨单位换算。
        return (metric.get('unit') == expected['unit']
                or (expected['value'] == 0 and expected['unit'] == 'files'
                    and metric.get('unit') in ('chunks', 'matches', 'lines')))

    def _verified_summary(self, trace: list[ToolCallRecord], citation: dict, scope: dict | None,
                          expected: dict | None) -> bool:
        """统计引用须由本题范围内的结果签发并实际回读，不能代替题目要求的文件引用。"""
        ref = citation.get('ref')
        if not scope or not expected or not isinstance(ref, str) or not ref:
            return False
        if citation.get('path') or citation.get('version_tag'):
            return False
        if citation.get('kb') and scope['kbs'] != [citation['kb']]:
            return False
        kbs = set(scope['kbs'])
        want_scope = expected.get('scope', 'corpus')
        for i, rec in enumerate(trace):
            meta = rec.raw_meta
            if meta.get('summary_ref') != ref or not self._matches_scope(trace, i, scope):
                continue
            if not meta.get('result_id') or not meta.get('query_id') or set(meta.get('summary_kbs') or []) != kbs:
                continue
            if any(key in citation and citation[key] != meta[key] for key in ('result_id', 'query_id')):
                continue
            if not self._record_matches_count(rec, expected):
                continue
            total = rec.total or {}
            aggregate = meta.get('aggregate')
            for read in trace[i + 1:]:
                if not read.ok or read.tool != 'files_read' or read.arguments.get('ref') != ref:
                    continue
                if read.arguments.get('kbs') and set(read.arguments['kbs']) != kbs:
                    continue
                proof = read.raw_meta.get('summary_read') or {}
                if proof.get('result_id') != meta['result_id'] or proof.get('query_id') != meta['query_id']:
                    continue
                # 翻页可改变 display_truncated。签发与回读都要独立满足精确、完整的计算范围。
                metric = proof.get('metric') or {}
                if metric != total or not reval.exact_total_for_scope(metric, proof.get('coverage') or {}, want_scope):
                    continue
                if proof.get('data') == aggregate and (aggregate is None or type(proof['data'].get('matched_files')) is int):
                    return True
        return False

    def _text_supports_scope_query(self, text: str, scope: dict) -> bool:
        # 编号沿用原有完整词元边界，不能把带版本后缀的近似编号当成查询依据。
        codes = {q.casefold() for q in scope.get('queries', []) if reval.extract_code_identifiers(q) == [q]}
        if codes:
            return any(code.casefold() in codes for code in reval.extract_code_identifiers(text))
        return self._question_attempt(text, scope)

    def _unrelated_count_refs(self, trace: list[ToolCallRecord], scope: dict) -> set[str]:
        """只核对具体行或块的引用。整文引用不要求翻到该文件或读完全文。"""
        passages = set()
        supported = set()
        for index, rec in enumerate(trace):
            if not rec.ok:
                continue
            # 同一统计范围的命中即使展示被截短，引用仍定位原命中。
            if rec.tool in ('search_keyword', 'files_grep', 'files_tree') and self._matches_scope(trace, index, scope):
                for _, page in self._result_pages(trace, index):
                    supported.update(hit['ref'] for hit in page.chunk_entries if hit.get('ref'))
            for item in rec.chunk_entries + rec.read_entries:
                ref = item.get('ref')
                if not ref or ref in supported:
                    continue
                # 块范围的文件树也会返回 kind=file，但保留了所选块的行号。
                kind = item.get('kind')
                if kind not in ('match', 'chunk', 'document_range') and not (kind == 'file' and item.get('line_start')):
                    continue
                passages.add(ref)
                text = item.get('text') or ''
                if item.get('content_truncated'):
                    # 不把截断处的半个编号当成独立词元。
                    end = len(text)
                    while end and re.fullmatch(rf'{reval.C1_ID_CHAR_CLASS}|{reval.C1_SEP_CHAR_CLASS}', text[end - 1]):
                        end -= 1
                    text = text[:end]
                if text and self._text_supports_scope_query(text, scope):
                    supported.add(ref)
        return passages - supported

    def _read_count_sample(self, trace: list[ToolCallRecord], scope: dict | None, expected: dict,
                           citations: dict[str, list[dict]], inline: list[dict]) -> bool:
        """题面锚点可由完整命中块直接提供。其他样本或截断的块需要同版回读。"""
        if not scope or not citations:
            return False

        for index, rec in self._count_results(trace, expected, scope):
            for hit in rec.chunk_entries:
                edition = _source_edition(hit)
                if not edition or edition[0] not in scope['kbs'] or not hit.get('ref'):
                    continue
                path = canonical_path(hit['path'], self.path_prefix)
                cited = citations.get(path)
                if not cited:
                    continue
                text = (hit.get('text') or '').strip()
                clipped = hit.get('content_truncated')
                if (not clipped and self._text_supports_scope_query(text, scope)
                        and any(ev['path'] == path and ev['anchor'] in text for ev in inline)
                        and any(c.get('ref') in (None, hit['ref']) for c in cited)):
                    return True
                reads = (rd for call in trace[index + 1:] if call.ok and call.tool == 'files_read'
                         for rd in call.read_entries)
                for rd in reads:
                    if _source_edition(rd) != edition or not rd.get('ref'):
                        continue
                    if rd['ref'] != hit['ref'] and not rd.get('whole_document'):
                        continue
                    # 截断预览可能仅有标题首字符，须直接在回读正文中核实查询条件。
                    body = (rd.get('text') or '').strip()
                    if not self._text_supports_scope_query(body, scope):
                        continue
                    if not clipped and text not in body and body not in text:
                        continue
                    if any(c.get('ref') in (None, hit['ref'], rd['ref']) for c in cited):
                        return True
        return False

    def _trace_supports_count(self, trace: list[ToolCallRecord], group: ControlGroupSpec,
                              expected_count: dict[str, Any], scope: dict | None = None) -> bool:
        want_val = expected_count['value']
        want_unit = expected_count['unit']
        want_scope = expected_count.get('scope', 'corpus')
        if group.surface_kind == 'fs_rg':
            members = self._fs_members(trace, scope or {})
            return want_scope == 'corpus' and want_unit == 'files' and members is not None and len(members) == want_val
        return any(self._count_results(trace, expected_count, scope))

    def _count_results(self, trace: list[ToolCallRecord], expected_count: dict, scope: dict | None):
        want_scope = expected_count.get('scope', 'corpus')
        for index, rec in enumerate(trace):
            if not rec.ok or rec.tool not in ('search_keyword', 'files_tree', 'files_grep', 'data_aggregate'):
                continue
            if rec.tool == 'data_aggregate' and not scope:
                continue
            tot = rec.total or {}
            if not reval.exact_total_for_scope(tot, rec.coverage or {}, want_scope):
                continue
            if scope and not self._matches_scope(trace, index, scope):
                continue
            if self._record_matches_count(rec, expected_count):
                yield from self._result_pages(trace, index)

    @staticmethod
    def _result_pages(trace: list[ToolCallRecord], index: int):
        # 只跟随同一次检索的游标。核实统计样本不要求读完全部页面。
        page = rec = trace[index]
        yield index, page
        for i in range(index + 1, len(trace)):
            if not page.next_cursor or page.cache_complete is False:
                break
            nxt = trace[i]
            if not nxt.ok or nxt.tool != 'results_page' or nxt.arguments.get('cursor') != page.next_cursor:
                continue
            if not rec.raw_meta.get('result_id') or nxt.raw_meta.get('result_id') != rec.raw_meta['result_id']:
                continue
            if nxt.arguments.get('result_id') and nxt.arguments['result_id'] != rec.raw_meta['result_id']:
                continue
            if nxt.total != rec.total or not reval.exact_total_for_scope(nxt.total or {}, nxt.coverage or {}):
                continue
            page = nxt
            yield i, page

    @staticmethod
    def _complete_pages(trace: list[ToolCallRecord], index: int) -> list[ToolCallRecord]:
        pages = [page for _, page in Grader._result_pages(trace, index)]
        last = pages[-1]
        if last.next_cursor or last.cache_complete is False or (last.coverage or {}).get('display_truncated'):
            return []
        return pages

    def _trace_supports_complete_set(self, trace: list[ToolCallRecord], group: ControlGroupSpec,
                                     scope: dict | None = None, expected: set[str] | None = None) -> bool:
        if group.surface_kind == 'fs_rg':
            members = self._fs_members(trace, scope or {})
            return members is not None and (expected is None or members == expected)
        for index, rec in enumerate(trace):
            if not rec.ok or rec.tool not in ('files_tree', 'search_keyword', 'files_grep'):
                continue
            if scope and not self._matches_scope(trace, index, scope):
                continue
            pages = self._complete_pages(trace, index)
            if not pages:
                continue
            paths = {p for page in pages for p in page.retrieved_paths}
            if expected is not None and {canonical_path(p, self.path_prefix) for p in paths} != expected:
                continue
            if reval.exact_total_for_scope(rec.total or {}, rec.coverage or {}):
                return True
        return False


# ---------- aggregation & report generation ----------

def _mean(vals: list[float]) -> float | None:
    return round(sum(vals) / len(vals), 4) if vals else None


def _p50(vals: list[float]) -> float | None:
    if not vals:
        return None
    s = sorted(vals)
    return round(s[len(s) // 2], 2)


def summarize_group_runs(results: list[dict[str, Any]], repeats: int = 1) -> dict[str, Any]:
    total = len(results)
    comparable = [r for r in results if r.get('comparable') is True]
    unsupported = [r for r in results if r.get('status') == 'unsupported_capability']
    passed = [r for r in comparable if r.get('passed') is True]
    failed = [r for r in comparable if r.get('passed') is False]

    failure_counts = {cat: 0 for cat in FAILURE_CATEGORIES}
    stage_counts = {st: 0 for st in STAGE_CATEGORIES}
    for r in failed:
        for fc in r.get('failure_attributions') or []:
            if fc in failure_counts:
                failure_counts[fc] += 1
        for sc in r.get('stage_attributions') or []:
            if sc in stage_counts:
                stage_counts[sc] += 1

    costs = [r['cost'] for r in results]
    tool_calls = [c['tool_calls'] for c in costs]
    steps = [c['steps'] for c in costs]
    read_chars = [c['read_chars'] for c in costs]
    response_chars = [c['response_chars'] for c in costs]
    explicit_read_chars = [c['explicit_read_chars'] for c in costs]
    latencies = [c['latency_ms'] for c in costs]
    model_calls = [c['model_calls'] for c in costs]
    tool_errors = sum(c['tool_errors'] for c in costs)
    total_tool_calls = sum(tool_calls)
    def complete_sum(key: str):
        # 缺报用量时保留未知，避免将部分任务的用量当作整组开销。
        if costs and all(c.get(key) is not None for c in costs):
            return sum(c[key] for c in costs)
        return None
    budget_exceeded_count = sum(1 for c in costs if c.get('budget_exceeded'))

    by_category: dict[str, dict[str, Any]] = {}
    for cat in sorted({r['category'] for r in results}):
        sub = [r for r in results if r['category'] == cat]
        sub_comp = [r for r in sub if r.get('comparable') is True]
        sub_pass = [r for r in sub_comp if r.get('passed') is True]
        sub_unsup = [r for r in sub if r.get('status') == 'unsupported_capability']
        sub_fail_counts = {fc: 0 for fc in FAILURE_CATEGORIES}
        for r in sub_comp:
            if r.get('passed') is False:
                for fc in r.get('failure_attributions') or []:
                    if fc in sub_fail_counts:
                        sub_fail_counts[fc] += 1
        by_category[cat] = {
            'total': len(sub),
            'comparable': len(sub_comp),
            'passed': len(sub_pass),
            'failed': len(sub_comp) - len(sub_pass),
            'unsupported': len(sub_unsup),
            'pass_rate': round(len(sub_pass) / len(sub_comp), 4) if sub_comp else None,
            'failure_attributions': sub_fail_counts,
        }

    # Fluctuation stats across repeats (SPEC §7.3: 记录重复次数和波动)
    repeat_pass_rates: list[float] = []
    if repeats > 1:
        for rep in range(repeats):
            rep_comp = [r for r in comparable if r.get('repeat') == rep]
            if rep_comp:
                repeat_pass_rates.append(sum(1 for r in rep_comp if r.get('passed')) / len(rep_comp))

    # Aggregate C3 server-side bounded scheduling telemetry if present in trace summaries.
    c3_calls = 0
    c3_steps = 0
    c3_calls_used = 0
    c3_extra_chars = 0
    c3_model_calls = 0
    c3_added = 0
    c3_promoted = 0
    c3_actions: dict[str, int] = {}
    c3_stops: dict[str, int] = {}
    for r in results:
        for step_rec in r.get('trace_summary') or []:
            c3 = step_rec.get('c3_schedule')
            if not isinstance(c3, dict):
                continue
            c3_calls += 1
            c3_steps += int(c3.get('steps_executed') or 0)
            c3_calls_used += int(c3.get('calls_used') or 0)
            c3_extra_chars += int(c3.get('extra_chars_used') or 0)
            c3_model_calls += int(c3.get('model_calls_used') or 0)
            c3_added += int(c3.get('added_candidates') or 0)
            c3_promoted += int(c3.get('promoted_candidates') or 0)
            act = str(c3.get('follow_up_action') or 'none')
            stp = str(c3.get('stop_reason') or 'unknown')
            c3_actions[act] = c3_actions.get(act, 0) + 1
            c3_stops[stp] = c3_stops.get(stp, 0) + 1
    c3_summary = None
    if c3_calls > 0:
        c3_summary = {
            'c3_ask_calls': c3_calls,
            'steps_executed_total': c3_steps,
            'calls_used_total': c3_calls_used,
            'extra_chars_total': c3_extra_chars,
            'model_calls_total': c3_model_calls,
            'added_candidates_total': c3_added,
            'promoted_candidates_total': c3_promoted,
            'actions': dict(sorted(c3_actions.items())),
            'stop_reasons': dict(sorted(c3_stops.items())),
        }

    return {
        'tasks_total': total,
        'comparable_tasks': len(comparable),
        'passed': len(passed),
        'failed': len(failed),
        'unsupported': len(unsupported),
        'pass_rate': round(len(passed) / len(comparable), 4) if comparable else None,
        'end_to_end_pass_rate': round(len(passed) / total, 4) if total else None,
        'failure_attributions': failure_counts,
        'stage_attributions': stage_counts,
        'cost_efficiency': {
            'tool_calls_total': total_tool_calls,
            'tool_calls_avg': _mean(tool_calls),
            'steps_avg': _mean(steps),
            'read_chars_total': sum(read_chars),
            'read_chars_avg': _mean(read_chars),
            'response_chars_total': sum(response_chars),
            'response_chars_avg': _mean(response_chars),
            'tool_schema_chars_avg': _mean([r['tool_schema_chars'] for r in results if 'tool_schema_chars' in r]),
            'explicit_read_chars_avg': _mean(explicit_read_chars),
            'latency_ms_p50': _p50(latencies),
            'latency_ms_avg': _mean(latencies),
            'mock_model_calls_total': sum(model_calls),
            'batch_references_attempted': sum(step.get('source_reads', 0) for r in results for step in r.get('trace_summary', [])),
            'tool_errors_total': tool_errors,
            'tool_error_rate': round(tool_errors / total_tool_calls, 4) if total_tool_calls else 0.0,
            'budget_exceeded_tasks': budget_exceeded_count,
            'tokens_total': complete_sum('tokens_used'),
            'input_tokens_total': complete_sum('input_tokens'),
            'output_tokens_total': complete_sum('output_tokens'),
            'reported_cost_usd': complete_sum('reported_cost_usd'),
            'estimated_cost_usd': None,
        },
        'c3_scheduler_summary': c3_summary,
        'repeats': repeats,
        'repeat_fluctuation': {
            'pass_rates': [round(x, 4) for x in repeat_pass_rates],
            'pass_rate_stdev': round(statistics.pstdev(repeat_pass_rates), 4) if len(repeat_pass_rates) > 1 else 0.0,
        },
        'by_category': by_category,
    }


def format_comparison_markdown(report: dict[str, Any]) -> str:
    suite = report.get('suite') or {}
    live_gap = report.get('live_model_gap') or {}
    lines = [
        f"# XRAG 独立 Agent 对照评测报告（C4 / 题集 {suite.get('revision')}）",
        '',
        f"- 执行模式：`{report.get('execution_mode')}`",
        *(['- 本次由含未提交改动的工作区构建。表中带 + 的提交号为基线。'] if report.get('environment', {}).get('worktree_dirty') else []),
        f"- 离线查询便捷参数：{'开启' if (report.get('environment') or {}).get('query_helpers') else '关闭'}",
        *(['- 离线执行器使用固定规则。D 组按预设流程交叉查证，分数不能用来推断真实模型理解 Skill 的效果。'] if report.get('execution_mode') == 'offline_deterministic' else []),
        f"- 语料哈希：`{(report.get('environment') or {}).get('corpus_sha256', '')[:16]}`（seed `{(report.get('environment') or {}).get('seed')}`，干扰文档 `{(report.get('environment') or {}).get('distractors')}`）",
        f"- 重复次数：`{report.get('repeats', 1)}`（随机顺序种子：`{report.get('order_seed')}`）",
        f"- 信息隔离校验：`{report.get('isolation_summary', {}).get('all_passed')}`（校验次数 `{report.get('isolation_summary', {}).get('checks_passed', 0)}`）",
        f"- 真实模型 / 付费试跑：`{'已执行' if live_gap.get('live_model_executed') else '未执行（单列缺口）'}` — {live_gap.get('reason', '')}",
        '',
        '## A–F 对照总表',
        '',
        '| 组别 | 状态 | 二进制提交 | 可比通过率 | 端到端通过 | 不可执行 | 查不到 | 找到了没读 | 读过判断错 | 引用错 | 计数错 | 平均调用 | 平均步数 | 平均读字符 | p50 ms | 模拟模型调用 | 错误率 | Token/费用 |',
        '|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|',
    ]
    groups = report.get('groups') or {}
    for gid in GROUP_ORDER:
        g = groups.get(gid) or {'status': 'not_run', 'label': CONTROL_GROUPS[gid].label, 'reason': '未纳入本轮运行'}
        label = g.get('label') or CONTROL_GROUPS[gid].label
        if g.get('status') != 'completed':
            lines.append(
                f"| {label} | 未执行 | — | — | — | — | — | — | — | — | — | — | — | — | — | — | — | {g.get('reason', '未执行')} |"
            )
            continue
        s = g['summary']
        fa = s['failure_attributions']
        ce = s['cost_efficiency']
        prov = g.get('binary_provenance') or {}
        rev_label = (
            f"`{str(prov['git_commit'])[:7]}{'+' if prov.get('worktree_dirty') else ''}`"
            if prov.get('git_commit')
            else (f"`{prov['engine']}`" if prov.get('engine') else '—')
        )
        pr = f"{s['pass_rate']*100:.1f}% ({s['passed']}/{s['comparable_tasks']})" if s['pass_rate'] is not None else '—'
        e2e = f"{s['end_to_end_pass_rate']*100:.1f}% ({s['passed']}/{s['tasks_total']})" if s['end_to_end_pass_rate'] is not None else '—'
        tok = f"{ce['tokens_total']}" if ce.get('tokens_total') is not None else '未知(离线)'
        lines.append(
            f"| {label} | 已完成 | {rev_label} | {pr} | {e2e} | {s['unsupported']} "
            f"| {fa['not_found']} | {fa['found_not_read']} | {fa['read_wrong_judgment']} | {fa['citation_error']} | {fa['count_error']} "
            f"| {ce['tool_calls_avg']} | {ce['steps_avg']} | {ce['read_chars_avg']} | {ce['latency_ms_p50']} "
            f"| {ce['mock_model_calls_total']} | {ce['tool_error_rate']} | {tok} |"
        )

    # Group binary provenance & C3 scheduler telemetry sections
    completed_ids = [gid for gid in GROUP_ORDER if (groups.get(gid) or {}).get('status') == 'completed']
    if completed_ids:
        lines += [
            '', '## 工具响应与模型用量', '',
            f"请求模式为 `{(report.get('environment') or {}).get('response_mode', 'standard')}`。按任务累计所有工具返回的 JSON 正文，MCP 只计算一次 content 中的文本。未计协议封装和工具定义。模型用量和美元费用仅按执行端报告汇总。",
            '',
            '工具清单按每个任务提供给执行器的工具定义单独计算，采用紧凑 JSON。是否进入模型上下文取决于客户端。', '',
            '| 组 | 平均资料字符 | 平均响应字符 | 响应字符合计 | 平均工具清单字符 | 输入 Token | 输出 Token | 报告费用（美元） |',
            '|---|---:|---:|---:|---:|---:|---:|---:|',
        ]
        for gid in completed_ids:
            cost = groups[gid]['summary']['cost_efficiency']
            fields = ('read_chars_avg', 'response_chars_avg', 'response_chars_total', 'tool_schema_chars_avg', 'input_tokens_total', 'output_tokens_total', 'reported_cost_usd')
            values = [str(cost[k]) if cost.get(k) is not None else '未知' for k in fields]
            lines.append(f"| {gid} | " + " | ".join(values) + " |")
        lines += ['', '## 各组二进制与运行来源', '']
        for gid in completed_ids:
            g = groups[gid]
            prov = g.get('binary_provenance') or {}
            if prov.get('engine'):
                lines.append(f"- **Group {gid}** (`{g.get('label')}`): engine=`{prov['engine']}` (raw filesystem/rg, zero XRAG MCP)")
            else:
                lines.append(
                    f"- **Group {gid}** (`{g.get('label')}`): git_commit=`{prov.get('git_commit') or 'unknown'}` "
                    f"· binary_mode=`{prov.get('binary_mode')}` · skill=`{g.get('skill_enabled')}` · c3_schedule=`{g.get('c3_scheduling')}`"
                )
        c3_groups = [gid for gid in completed_ids if (groups[gid]['summary'].get('c3_scheduler_summary'))]
        if c3_groups:
            lines += ['', '## C3 有界调度服务端遥测（`strategy.schedule`）', '']
            for gid in c3_groups:
                c3s = groups[gid]['summary']['c3_scheduler_summary']
                lines.append(
                    f"- **Group {gid}**: `ask(schedule=true)` 调用 `{c3s['c3_ask_calls']}` 次，"
                    f"执行追加步数 `{c3s['steps_executed_total']}`，底层追加调用 `{c3s['calls_used_total']}`，"
                    f"新增候选 `{c3s['added_candidates_total']}`，提升候选 `{c3s['promoted_candidates_total']}`，"
                    f"额外字符 `{c3s['extra_chars_total']}`，额外模型调用 `{c3s['model_calls_total']}`；"
                    f"动作分布 `{c3s['actions']}`，停止原因 `{c3s['stop_reasons']}`。"
                )

    gaps = report.get('unexecuted_gaps') or []
    if gaps:
        lines += ['', '## 未执行项与可比性缺口', '']
        for item in gaps:
            lines.append(f"- **{item.get('scope')}**：{item.get('reason')}")

    # Per-category summary for completed groups
    if completed_ids:
        lines += ['', '## 按题型通过情况（仅已执行组）', '']
        all_cats = sorted({
            cat
            for gid in completed_ids
            for cat in (groups[gid]['summary'].get('by_category') or {}).keys()
        })
        header = '| 题型 | ' + ' | '.join(completed_ids) + ' |'
        sep = '|---|' + '|'.join('---:' for _ in completed_ids) + '|'
        lines += [header, sep]
        for cat in all_cats:
            cells = []
            for gid in completed_ids:
                cinfo = (groups[gid]['summary'].get('by_category') or {}).get(cat)
                if not cinfo:
                    cells.append('—')
                elif cinfo['comparable'] == 0 and cinfo['unsupported'] > 0:
                    cells.append(f"不可执行({cinfo['unsupported']})")
                else:
                    extra = f" / 不可执行{cinfo['unsupported']}" if cinfo['unsupported'] else ''
                    cells.append(f"{cinfo['passed']}/{cinfo['comparable']}{extra}")
            lines.append(f"| {cat} | " + ' | '.join(cells) + ' |')

    # Failed case breakdown for diagnostic actionability (grouped per task across repeats)
    repeats = int(report.get('repeats') or 1)
    lines += ['', '## 失败归因明细（按组）', '']
    for gid in completed_ids:
        failed_cases = [r for r in groups[gid].get('results', []) if r.get('status') == 'failed']
        unsup_cases = [r for r in groups[gid].get('results', []) if r.get('status') == 'unsupported_capability']
        lines.append(f"### {groups[gid].get('label', gid)}")
        if not failed_cases and not unsup_cases:
            lines.append('- 全部可比任务通过，无失败项。')
        by_tid: dict[str, list[dict[str, Any]]] = {}
        for r in failed_cases:
            by_tid.setdefault(r['task_id'], []).append(r)
        for tid in sorted(by_tid):
            rows = by_tid[tid]
            attrs = ', '.join(sorted({a for r in rows for a in (r.get('failure_attributions') or [])}))
            rep_note = f" ({len(rows)}/{repeats} 轮)" if repeats > 1 else ''
            lines.append(f"- `{tid}` ({rows[0]['category']}){rep_note}: `[{attrs}]` — verdict=`{rows[0]['details'].get('verdict')}`")
        by_utid: dict[str, list[dict[str, Any]]] = {}
        for r in unsup_cases:
            by_utid.setdefault(r['task_id'], []).append(r)
        for tid in sorted(by_utid):
            rows = by_utid[tid]
            rep_note = f" ({len(rows)}/{repeats} 轮)" if repeats > 1 else ''
            lines.append(f"- `{tid}` ({rows[0]['category']}){rep_note}: `[unsupported_capability]` — {rows[0]['details'].get('note')}")
        lines.append('')

    return '\n'.join(lines).rstrip() + '\n'


# ---------- orchestration (isolated per-session execution) ----------

def run_group_evaluation(
    group: ControlGroupSpec,
    suite_data: dict[str, Any],
    executor: AgentExecutor,
    budget_config: BudgetConfig,
    *,
    sandbox_factory: Callable[[dict[str, Any], BudgetTracker, str], ToolSandbox],
    apply_version_change: Callable[[], None],
    capture_pre_update_refs: Callable[[], dict[str, Any]],
    path_prefix: str = '',
    ref_resolver: Callable[[str], str | None] | None = None,
    skill_text: str | None = None,
    repeats: int = 1,
    order_seed: int = 20261216,
    binary_provenance: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Execute one control group across all tasks with fresh isolated sessions per (repeat, task)."""
    grader = Grader(path_prefix=path_prefix, ref_resolver=ref_resolver)
    cases = list(suite_data['cases'])
    pre_cases = [c for c in cases if (c['public'].get('version_context') or {}).get('phase', 'pre_update') == 'pre_update']
    post_cases = [c for c in cases if (c['public'].get('version_context') or {}).get('phase') == 'post_update']

    saved_version_refs = capture_pre_update_refs() if post_cases else {}
    all_results: list[dict[str, Any]] = []
    execution_orders: list[list[str]] = []
    isolation_checks = 0

    def _run_batch(batch: list[dict[str, Any]], phase: str, rep: int, rng: random.Random) -> list[str]:
        nonlocal isolation_checks
        ordered = list(batch)
        rng.shuffle(ordered)
        ids: list[str] = []
        for raw_case in ordered:
            ids.append(raw_case['public']['id'])
            tracker = BudgetTracker(budget_config)
            sandbox = sandbox_factory(raw_case, tracker, phase)
            runtime_vctx = None
            if phase == 'post_update' and (raw_case['public'].get('version_context') or {}).get('requires_saved_ref'):
                if group.supports_version_history and saved_version_refs:
                    runtime_vctx = {
                        'saved_ref': saved_version_refs.get('saved_ref'),
                        'saved_handle': saved_version_refs.get('saved_handle'),
                    }
            payload, iso_audit = build_executor_payload(
                raw_case,
                group,
                sandbox.tool_schemas(),
                budget_config,
                runtime_version_context=runtime_vctx,
                instructions=sandbox.instructions,
                guidance_text=skill_text,
            )
            isolation_checks += 1
            tool_schema_chars = len(json.dumps(payload['tools'], ensure_ascii=False, separators=(',', ':')))
            submission = executor.run(payload, sandbox)
            graded = grader.grade(raw_case, submission, sandbox.trace, group, tracker.snapshot())
            graded['repeat'] = rep
            graded['tool_schema_chars'] = tool_schema_chars
            graded['isolation_audit'] = iso_audit
            graded['trace_summary'] = [
                {
                    'seq': t.seq,
                    'step': t.step,
                    'tool': t.tool,
                    'ok': t.ok,
                    'error_code': t.error_code,
                    'ms': t.ms,
                    'read_chars': t.read_chars,
                    'response_chars': t.response_chars,
                    'model_calls': t.model_calls,
                    **({'source_reads': t.raw_meta['source_reads']} if 'source_reads' in t.raw_meta else {}),
                    **({'c3_schedule': t.raw_meta['c3_schedule']} if 'c3_schedule' in t.raw_meta else {}),
                }
                for t in sandbox.trace
            ]
            all_results.append(graded)
        return ids

    # Pre-update phase across repeats (before corpus version change)
    pre_orders: list[list[str]] = []
    for rep in range(repeats):
        rng = random.Random(order_seed + rep * 1009 + ord(group.group_id))
        pre_orders.append(_run_batch(pre_cases, 'pre_update', rep, rng))

    # Apply version change once between pre_update and post_update tasks
    if post_cases:
        apply_version_change()
        for rep in range(repeats):
            rng = random.Random(order_seed + rep * 1009 + 500 + ord(group.group_id))
            post_ids = _run_batch(post_cases, 'post_update', rep, rng)
            execution_orders.append(pre_orders[rep] + post_ids)
    else:
        execution_orders = pre_orders

    return {
        'group_id': group.group_id,
        'label': group.label,
        'purpose': group.purpose,
        'surface_kind': group.surface_kind,
        'mcp_profile': group.mcp_profile,
        'skill_enabled': group.skill_enabled,
        'c3_scheduling': group.c3_scheduling,
        'status': 'completed',
        'binary_provenance': binary_provenance or {},
        'execution_orders': execution_orders,
        'isolation_checks_passed': isolation_checks,
        'summary': summarize_group_runs(all_results, repeats=repeats),
        'results': all_results,
    }


def build_report_envelope(
    *,
    suite_data: dict[str, Any],
    groups_data: dict[str, dict[str, Any]],
    executor: AgentExecutor,
    budget: BudgetConfig,
    environment: dict[str, Any],
    repeats: int,
    order_seed: int,
    extra_gaps: list[dict[str, str]] | None = None,
) -> dict[str, Any]:
    full_groups: dict[str, dict[str, Any]] = {}
    unexecuted_gaps: list[dict[str, str]] = list(extra_gaps or [])
    total_iso_checks = 0
    for gid in GROUP_ORDER:
        spec = CONTROL_GROUPS[gid]
        if gid in groups_data:
            full_groups[gid] = groups_data[gid]
            if groups_data[gid].get('status') == 'completed':
                total_iso_checks += int(groups_data[gid].get('isolation_checks_passed') or 0)
            else:
                unexecuted_gaps.append({
                    'scope': f'Group {gid} ({spec.label})',
                    'reason': groups_data[gid].get('reason') or '未执行',
                })
        else:
            reason = (
                'C3 有界调度尚未合入（PLAN §2/§5 C4：最终 A–F 全量对照需待 C3 落地后执行）'
                if gid == 'F'
                else '未纳入本轮运行组别'
            )
            full_groups[gid] = {
                'group_id': gid,
                'label': spec.label,
                'purpose': spec.purpose,
                'surface_kind': spec.surface_kind,
                'mcp_profile': spec.mcp_profile,
                'skill_enabled': spec.skill_enabled,
                'c3_scheduling': spec.c3_scheduling,
                'status': 'not_run',
                'reason': reason,
            }
            unexecuted_gaps.append({'scope': f'Group {gid} ({spec.label})', 'reason': reason})

    live_executed = bool(executor.is_live_paid_model)
    if not live_executed:
        live_reason = (
            '离线确定性基线模式；未执行真实模型或付费 API 试跑'
            '（遵循 PLAN §5 C4 & §6：合成回归不使用生产资料或收费模型）。'
        )
        unexecuted_gaps.append({'scope': '真实模型 / 付费 Agent 试跑', 'reason': live_reason})
    else:
        live_reason = f'已执行外部模型适配：{executor.name} (model={executor.model_id}, reasoning={executor.reasoning_effort})'

    # Explicitly document that real external Qdrant/Neo4j Direct backend was not exercised in local Server MCP runs.
    if not any('Direct' in g.get('scope', '') for g in unexecuted_gaps):
        unexecuted_gaps.append({
            'scope': '真实 Qdrant / Neo4j Direct 后端',
            'reason': '本轮 B–F 组均运行于本机 xrag-server（SQLite + 本机字符二元组模拟模型）；未启动外部 Qdrant/Neo4j Direct 容器。',
        })

    return {
        'harness_revision': HARNESS_REVISION,
        'suite': {
            'name': suite_data['name'],
            'revision': suite_data['revision'],
            'cases': len(suite_data['cases']),
        },
        'execution_mode': executor.execution_mode,
        'executor': {
            'name': executor.name,
            'model_id': executor.model_id,
            'reasoning_effort': executor.reasoning_effort,
            'is_live_paid_model': live_executed,
        },
        'budget': budget.to_dict(),
        'repeats': repeats,
        'order_seed': order_seed,
        'environment': environment,
        'isolation_summary': {
            'all_passed': True,
            'checks_passed': total_iso_checks,
            'executor_visible_fields': list((suite_data.get('isolation_contract') or {}).get('executor_visible_fields') or []),
            'grader_only_fields': list((suite_data.get('isolation_contract') or {}).get('grader_only_fields') or []),
        },
        'live_model_gap': {
            'live_model_executed': live_executed,
            'paid_api_calls': None if live_executed else 0,
            'reason': live_reason,
            'how_to_enable': '传入 --live-cmd "<cmd>" --live-model "<model>" --allow-live-model 以在同一模型与预算下运行真实 Agent。',
        },
        'unexecuted_gaps': unexecuted_gaps,
        'groups': full_groups,
    }


def _parse_group_revs(entries: list[str]) -> dict[str, str]:
    out: dict[str, str] = {}
    for entry in entries:
        if '=' not in entry:
            raise ValueError(f'--group-rev must be GROUP=COMMIT_SHA, got {entry}')
        gid, rev = entry.split('=', 1)
        gid = gid.strip().upper()
        if gid not in CONTROL_GROUPS or gid == 'A':
            raise ValueError(f'invalid MCP group for --group-rev: {gid}')
        out[gid] = rev.strip()
    return out


def _parse_group_bins(entries: list[str]) -> dict[str, Path]:
    out: dict[str, Path] = {}
    for entry in entries:
        if '=' not in entry:
            raise ValueError(f'--group-bin must be GROUP=/path/to/xrag-server, got {entry}')
        gid, p = entry.split('=', 1)
        gid = gid.strip().upper()
        if gid not in CONTROL_GROUPS or gid == 'A':
            raise ValueError(f'invalid MCP group for --group-bin: {gid}')
        out[gid] = Path(p).resolve()
    return out


def _start_xrag_server_for_corpus(
    server_bin: Path,
    cli_bin: Path,
    models: reval.MockModels,
    corpus_src: Path,
    work_dir: Path,
    kb: str,
) -> dict[str, Any]:
    work_dir.mkdir(parents=True, exist_ok=True)
    data = work_dir / 'data'
    cfg = work_dir / 'client.json'
    reval.sh([server_bin, 'init', '--data', data, '--examples', corpus_src])
    port = reval.free_port()
    url = f'http://127.0.0.1:{port}'
    log_f = open(work_dir / 'server.log', 'w', encoding='utf-8')
    proc = subprocess.Popen(
        [str(server_bin), 'serve', '--data', str(data), '--listen', f'127.0.0.1:{port}', '--workers', 'embedded'],
        stdout=log_f,
        stderr=subprocess.STDOUT,
    )
    ready = False
    for _ in range(120):
        try:
            with reval.LOOPBACK.open(url + '/healthz', timeout=2):
                ready = True
                break
        except OSError:
            time.sleep(0.1)
    if not ready:
        proc.terminate()
        log_f.close()
        raise RuntimeError(f'xrag-server failed to start in {work_dir}')

    def cli(*argv):
        return json.loads(reval.sh([cli_bin, '--config', cfg, *argv, '--profile', 'e']) or 'null')

    reval.sh([cli_bin, '--config', cfg, 'profile', 'add', 'e', '--server', url, '--key-file', data / 'admin.key', '--kb', kb])
    rev = cli('kb', 'settings', kb).get('revision', 0)
    settings = work_dir / 'settings.json'
    settings.write_text(json.dumps({
        'expected_revision': rev,
        'settings': {
            'providers': {
                'embedding': {'url': models.url, 'model': 'bigram-hash', 'dimension': reval.DIMENSION, 'revision': 'v1'},
                'rerank': {'url': models.url, 'model': 'bigram-overlap'},
            },
        },
    }), encoding='utf-8')
    cli('kb', 'settings', kb, '--data', f'@{settings}')
    job = cli('build', 'run', kb, '--wait')
    if job.get('state') != 'succeeded':
        proc.terminate()
        log_f.close()
        raise RuntimeError(f'build {kb} failed: {job}')
    key = (data / 'admin.key').read_text(encoding='utf-8').strip()
    return {
        'proc': proc,
        'log_f': log_f,
        'url': url,
        'key': key,
        'data': data,
        'cli': cli,
        'kb': kb,
    }


def run_benchmark(args: argparse.Namespace) -> dict[str, Any]:
    suite_data = json.loads(args.cases.read_text(encoding='utf-8'))
    corpus_spec = suite_data['corpus_spec']
    skill_text = SKILL_PATH.read_text(encoding='utf-8') if SKILL_PATH.is_file() else ''
    requested = [g.strip().upper() for g in args.groups.split(',') if g.strip()]
    for g in requested:
        if g not in CONTROL_GROUPS:
            raise ValueError(f'unknown control group: {g}')
    if args.enable_group_f and 'F' not in requested:
        requested.append('F')

    group_bins = _parse_group_bins(args.group_bin or [])
    group_revs = _parse_group_revs(getattr(args, 'group_rev', None) or [])
    budget = BudgetConfig(
        max_steps=args.max_steps,
        max_tool_calls=args.max_tool_calls,
        max_read_chars=args.max_read_chars,
        max_latency_ms=args.max_latency_ms,
        max_tokens=args.max_tokens,
    )
    if args.live_cmd:
        executor: AgentExecutor = ExternalCommandAgentAdapter(
            args.live_cmd.split(),
            model_id=args.live_model or 'unknown-live-model',
            reasoning_effort=args.live_reasoning,
            allow_live_model=args.allow_live_model,
        )
    else:
        executor = DeterministicPolicyExecutor(query_helpers=args.query_helpers)

    models = reval.MockModels()
    started_servers: list[dict[str, Any]] = []
    extra_gaps: list[dict[str, str]] = []
    version = reval.source_version()
    git_head = version['git_head']

    with tempfile.TemporaryDirectory(prefix='xrag-c4-agent-eval-') as tmp_str:
        tmp = Path(tmp_str)
        try:
            corpus_base = tmp / 'corpus-base'
            reval.materialize(
                corpus_base,
                args.distractors,
                args.seed,
                corpus_spec['forbidden_in_distractors'],
            )
            c_hash = reval.corpus_hash(corpus_base)
            env_info = {
                'platform': platform.platform(),
                **version,
                'response_mode': 'compact' if args.compact else 'standard',
                'query_helpers': args.query_helpers,
                'distractors': args.distractors,
                'seed': args.seed,
                'corpus_sha256': c_hash,
                'rg_available': bool(shutil.which('rg')),
            }

            # Build HEAD binaries once if any MCP group is requested.
            need_mcp = any(g != 'A' for g in requested)
            head_server_bin: Path | None = None
            head_cli_bin: Path | None = None
            if need_mcp:
                bins = tmp / 'bin'
                bins.mkdir(parents=True, exist_ok=True)
                head_cli_bin = bins / 'xrag'
                reval.sh(['go', 'build', '-o', head_cli_bin, './cmd/xrag'], cwd=ROOT)
                if any(g not in group_bins for g in requested if g != 'A'):
                    head_server_bin = bins / 'xrag-server'
                    reval.sh(['go', 'build', '-o', head_server_bin, './cmd/xrag-server'], cwd=ROOT)

            groups_data: dict[str, dict[str, Any]] = {}
            change = corpus_spec['version_change']
            kb = corpus_spec['kb']

            for gid in GROUP_ORDER:
                if gid not in requested:
                    continue
                spec = CONTROL_GROUPS[gid]

                if spec.surface_kind == 'fs_rg':
                    group_corpus = tmp / f'corpus-{gid}'
                    shutil.copytree(corpus_base, group_corpus)

                    def _apply_fs_change(root_dir=group_corpus):
                        p = root_dir / change['path']
                        p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')

                    groups_data[gid] = run_group_evaluation(
                        spec,
                        suite_data,
                        executor,
                        budget,
                        sandbox_factory=lambda _c, trk, _ph, root_dir=group_corpus: FsRgSandbox(root_dir, trk),
                        apply_version_change=_apply_fs_change,
                        capture_pre_update_refs=lambda: {},
                        path_prefix='',
                        skill_text=None,
                        repeats=args.repeats,
                        order_seed=args.order_seed,
                        binary_provenance={'engine': 'rg' if shutil.which('rg') else 'python_re'},
                    )
                    continue

                # MCP group (B–F): launch an isolated local xrag-server instance for clean version lifecycle.
                srv_bin = group_bins.get(gid) or head_server_bin
                assert srv_bin is not None and head_cli_bin is not None
                used_head_bin = gid not in group_bins
                srv = _start_xrag_server_for_corpus(
                    srv_bin, head_cli_bin, models, corpus_base, tmp / f'server-{gid}', kb,
                )
                started_servers.append(srv)
                mcp_client = reval.HttpMCP(srv['url'], srv['key'])
                hist_refs: set[str] = set()

                def _capture_mcp_refs(client=mcp_client, target_kb=kb, hrefs=hist_refs):
                    r = client.rpc('tools/call', {
                        'name': 'search_keyword',
                        'arguments': {'kbs': [target_kb], 'q': change['keyword'], 'save_scope': 'required'},
                    })
                    body = json.loads(r['result']['content'][0]['text'])
                    items = body.get('items') or []
                    ref = items[0]['ref'] if items else None
                    handle = body.get('handle')
                    if ref:
                        hrefs.add(ref)
                    return {'saved_ref': ref, 'saved_handle': handle}

                def _apply_mcp_change(server_ctx=srv, target_kb=kb):
                    p = server_ctx['data'] / 'sources' / target_kb / change['path']
                    p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')
                    job = server_ctx['cli']('build', 'run', target_kb, '--wait')
                    if job.get('state') != 'succeeded':
                        raise RuntimeError(f'rebuild {target_kb} failed: {job}')

                def _make_mcp_sandbox(raw_case, tracker, _phase, client=mcp_client, profile=spec.mcp_profile, hrefs=hist_refs):
                    return McpToolSandbox(
                        client,
                        models,
                        tracker,
                        mcp_profile=profile or 'phase_a',
                        authorized_kbs=list(raw_case['public'].get('kbs') or [kb]),
                        historical_refs=hrefs,
                        compact=args.compact,
                    )

                prov = {
                    'server_binary': str(srv_bin),
                    'binary_mode': 'head_with_surface_adapter' if used_head_bin else 'explicit_group_binary',
                    'git_commit': git_head if used_head_bin else group_revs.get(gid),
                    'worktree_dirty': version['worktree_dirty'] if used_head_bin else None,
                    'git_head_if_head_bin': git_head if used_head_bin else None,
                }
                def _resolve_ref_for_grader(ref: str, client=mcp_client) -> str | None:
                    r = client.rpc('tools/call', {'name': 'files_read', 'arguments': {'ref': ref}})
                    res = r.get('result') or {}
                    if res.get('isError'):
                        return None
                    body = json.loads(((res.get('content') or [{}])[0]).get('text', '{}'))
                    return (body.get('data') or {}).get('path')

                groups_data[gid] = run_group_evaluation(
                    spec,
                    suite_data,
                    executor,
                    budget,
                    sandbox_factory=_make_mcp_sandbox,
                    apply_version_change=_apply_mcp_change,
                    capture_pre_update_refs=_capture_mcp_refs,
                    path_prefix='manual/',
                    ref_resolver=_resolve_ref_for_grader,
                    skill_text=skill_text if spec.skill_enabled else None,
                    repeats=args.repeats,
                    order_seed=args.order_seed,
                    binary_provenance=prov,
                )

            # Explicitly disclose when Groups B/C/E share HEAD binary rather than historical git checkouts.
            shared_head_groups = [
                gid for gid in ('B', 'C', 'D', 'E')
                if gid in groups_data
                and (groups_data[gid].get('binary_provenance') or {}).get('binary_mode') == 'head_with_surface_adapter'
            ]
            if len(shared_head_groups) > 1 and ('C' in shared_head_groups and 'E' in shared_head_groups):
                extra_gaps.append({
                    'scope': f"历史二进制对照（组别 {','.join(shared_head_groups)}）",
                    'reason': (
                        f"本轮单工作树试跑中 {','.join(shared_head_groups)} 共用当前 HEAD 二进制 `{git_head[:7]}` "
                        '（按组别严格隔离工具 Schema 与 Skill 表面）。要单独测量 Phase A 相对 `#19` 的服务端代码修复差值，'
                        '请通过 `--group-bin B=<main-bin> --group-bin C=<pr19-bin> --group-bin D=<pr19-bin>` 挂载历史二进制。'
                    ),
                })

            return build_report_envelope(
                suite_data=suite_data,
                groups_data=groups_data,
                executor=executor,
                budget=budget,
                environment=env_info,
                repeats=args.repeats,
                order_seed=args.order_seed,
                extra_gaps=extra_gaps,
            )
        finally:
            for srv in started_servers:
                try:
                    srv['proc'].terminate()
                    srv['proc'].wait(timeout=10)
                except Exception:
                    pass
                try:
                    srv['log_f'].close()
                except Exception:
                    pass
            models.close()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--cases', type=Path, default=AGENT_CASES_PATH, help='独立 Agent 题集 JSON 路径')
    parser.add_argument('--groups', type=str, default='A,B,C,D,E,F', help='运行的对照组，逗号分隔（A..F；如 A,B,C,D,E 或 A,B,C,D,E,F）')
    parser.add_argument('--enable-group-f', action='store_true', help='兼容开关：若 --groups 未含 F 则追加 F 组（C3 有界调度）')
    parser.add_argument('--compact', action='store_true', help='在 MCP 查询中显式请求精简响应，目录组保持原样')
    parser.add_argument('--group-bin', action='append', default=[], help='为指定 MCP 组挂载独立 xrag-server 二进制，如 C=/path/to/server')
    parser.add_argument('--group-rev', action='append', default=[], help='为通过 --group-bin 挂载的组记录精确 Git 提交 SHA，如 B=b08dd2c')
    parser.add_argument('--distractors', type=int, default=36)
    parser.add_argument('--seed', type=int, default=20261216)
    parser.add_argument('--repeats', type=int, default=1, help='每组随机顺序重复次数')
    parser.add_argument('--order-seed', type=int, default=20261216, help='题目顺序随机化种子')
    parser.add_argument('--max-steps', type=int, default=8)
    parser.add_argument('--max-tool-calls', type=int, default=10)
    parser.add_argument('--max-read-chars', type=int, default=24000)
    parser.add_argument('--max-latency-ms', type=float, default=30000.0)
    parser.add_argument('--max-tokens', type=int, default=None)
    parser.add_argument('--live-cmd', type=str, default=None, help='外部真实 Agent 命令（需同时显式传入 --allow-live-model）')
    parser.add_argument('--live-model', type=str, default=None)
    parser.add_argument('--live-reasoning', type=str, default=None)
    parser.add_argument('--allow-live-model', action='store_true', help='显式授权运行外部/付费模型适配')
    parser.add_argument('--report', type=Path, required=True, help='JSON 报告输出路径')
    parser.add_argument('--summary', type=Path, required=True, help='Markdown 摘要输出路径')
    parser.add_argument('--query-helpers', action='store_true', help='离线策略按需发现，使用文件计数和逐跳取证，并按题意核查图外正文')
    args = parser.parse_args(argv)
    if args.query_helpers and args.live_cmd:
        parser.error('--query-helpers 只控制离线策略，真实 Agent 自主选择工具和参数')

    report = run_benchmark(args)
    md = format_comparison_markdown(report)
    args.report.parent.mkdir(parents=True, exist_ok=True)
    args.summary.parent.mkdir(parents=True, exist_ok=True)
    args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    args.summary.write_text(md, encoding='utf-8')
    print(json.dumps({
        'report': str(args.report),
        'summary': str(args.summary),
        'groups_completed': [g for g, d in report['groups'].items() if d.get('status') == 'completed'],
        'groups_not_run': [g for g, d in report['groups'].items() if d.get('status') != 'completed'],
        'live_model_executed': report['live_model_gap']['live_model_executed'],
    }, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
