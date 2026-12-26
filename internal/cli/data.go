package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"runtime"
	"strings"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/scripts"
)

const dataHelp = `
统计知识库文件（local / Server）
  xrag data aggregate --group-by fields.team --distinct-by fields.record_id --local ./examples/notes --kb demo

只在本机查看或导出表数据（Python 3.11+）
  xrag data inspect INPUT [--table NAME]
  xrag data query INPUT [--table NAME] [--select COLUMNS | --group-by COLUMNS] [--distinct-by ID] [--filters JSON]
  xrag data export INPUT [--table NAME] --mapping MAP.json --out NEW_DIRECTORY [--dry-run]`

// 文件由调用者在本机选择。服务端和 MCP 不提供此入口，也不接受任意 SQL。
func localData(args []string, out io.Writer) error {
	python, err := exec.LookPath("python3")
	opts := []string{"-P", "-B", "-X", "utf8", "-"}
	if err != nil && runtime.GOOS == "windows" {
		python, err = exec.LookPath("py")
		opts = append([]string{"-3"}, opts...)
	}
	missing := core.Err("CAPABILITY_UNAVAILABLE", "xrag data 需要 Python 3.11 或更高版本，请检查当前环境中的 python3", 422)
	if err != nil {
		return missing
	}
	// -P 防止在数据目录加载同名 Python 模块，stdin 避免平台命令行长度限制。
	cmd := exec.Command(python, append(opts, args...)...)
	cmd.Stdin = strings.NewReader(scripts.DataQuery)
	cmd.Stdout = out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var detail struct{ Error string }
		if json.Unmarshal(stderr.Bytes(), &detail) == nil && detail.Error != "" {
			return core.Err("INVALID_ARGUMENT", detail.Error, 400)
		}
		if cmd.ProcessState == nil || strings.Contains(stderr.String(), "Unknown option: -P") {
			return missing
		}
		return core.Err("DATA_QUERY_FAILED", "请检查 Python 环境和输入文件，可用 xrag data inspect --help 查看要求", 422)
	}
	return nil
}
