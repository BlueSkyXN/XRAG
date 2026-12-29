// Package scripts 将离线表查询工具随客户端分发，执行时无需从工作目录加载脚本。
package scripts

import _ "embed"

//go:embed xrag_data.py
var DataQuery string
