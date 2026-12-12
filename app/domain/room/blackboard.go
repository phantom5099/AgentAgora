// 本文件实现共享黑板条目的摘要长度上限校验、可选按行切片与动作解析等纯领域逻辑。
package room

import (
	"fmt"
	"strings"
)

// MaxStateSummaryBytes 限制共享黑板条目摘要的最大 UTF-8 字节数，确保索引快照保持轻量。
const MaxStateSummaryBytes = 512

// stateAction 是经入口边界解析铅封后的共享黑板操作类型，仅限包内构造。
type stateAction struct {
	// val 保存规范化后的动作名（"list"、"get"、"set" 或 "delete"）。
	val string
}

var (
	// stateActionList 表示列举房间黑板轻量索引目录（不含正文 Value）。
	stateActionList = stateAction{val: "list"}
	// stateActionGet 表示读取单个黑板条目的正文内容（默认返回完整正文，可选按行切片）。
	stateActionGet = stateAction{val: "get"}
	// stateActionSet 表示创建或覆盖写入单个黑板条目（含可选摘要与乐观锁版本校验）。
	stateActionSet = stateAction{val: "set"}
	// stateActionDelete 表示删除单个黑板条目。
	stateActionDelete = stateAction{val: "delete"}
)

// parseStateAction 严格解析共享黑板动作；入参为空时默认为 "list"，非法动作返回 ErrInvalidArgument。
func parseStateAction(raw string) (stateAction, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "list":
		return stateActionList, nil
	case "get":
		return stateActionGet, nil
	case "set":
		return stateActionSet, nil
	case "delete":
		return stateActionDelete, nil
	default:
		return stateAction{}, fmt.Errorf("%w: action must be 'list', 'get', 'set', or 'delete', got %q", ErrInvalidArgument, raw)
	}
}

// sliceStateLines 按 1-based 行窗口对黑板正文执行零重拼字节切片，保留原始换行符并报告是否仍有后续行。
// 调用前须已校验 startLine >= 0 与 maxLines >= 0；startLine=0 默认第 1 行，maxLines=0 表示不限制行数直至文末。
func sliceStateLines(value string, startLine, maxLines int) (string, int, int, bool) {
	if value == "" {
		return "", 0, 0, false
	}
	if startLine == 0 {
		startLine = 1
	}
	hasLimit := maxLines > 0

	curLine := 1
	startByte := -1
	endByte := -1
	actualEnd := 0
	hasMore := false

	lineStart := 0
	for i := 0; i < len(value); i++ {
		if value[i] == '\n' {
			lineEnd := i + 1
			if curLine == startLine {
				startByte = lineStart
			}
			if startByte >= 0 && (!hasLimit || curLine-startLine < maxLines) {
				endByte = lineEnd
				actualEnd = curLine
			} else if startByte >= 0 && hasLimit && curLine-startLine == maxLines {
				hasMore = true
				break
			}
			curLine++
			lineStart = lineEnd
		}
	}
	if !hasMore && lineStart < len(value) {
		if curLine == startLine {
			startByte = lineStart
		}
		if startByte >= 0 && (!hasLimit || curLine-startLine < maxLines) {
			endByte = len(value)
			actualEnd = curLine
		} else if startByte >= 0 && hasLimit && curLine-startLine == maxLines {
			hasMore = true
		}
	}
	if startByte < 0 {
		return "", 0, 0, false
	}
	if startByte == 0 && endByte == len(value) {
		return value, startLine, actualEnd, hasMore
	}
	return strings.Clone(value[startByte:endByte]), startLine, actualEnd, hasMore
}
