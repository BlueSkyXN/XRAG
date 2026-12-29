-- 由数据库管理员在已有 public.vector 扩展的专用数据库内执行一次。
-- 查询角色仅需 schema USAGE 和表 SELECT。同步角色另需 INSERT 和 DELETE。
BEGIN;
CREATE SCHEMA xrag;
CREATE TABLE xrag.vector_chunk (
    origin_id  text NOT NULL,
    kb         text NOT NULL,
    edition_id text NOT NULL,
    chunk_id   text NOT NULL,
    generation text NOT NULL,
    embedding  public.vector NOT NULL,
    PRIMARY KEY (origin_id, kb, chunk_id)
);
COMMIT;
