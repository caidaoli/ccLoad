package builtin

import (
	"strings"
	"unicode/utf8"

	"ccLoad/internal/protocol/cliproxy/applypatch"
	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
)

const (
	barePatchBegin       = "*** Begin Patch"
	barePatchEnd         = "*** End Patch"
	barePatchEnvironment = "*** Environment ID: "
	barePatchAdd         = "*** Add File: "
	barePatchDelete      = "*** Delete File: "
	barePatchUpdate      = "*** Update File: "
	barePatchMove        = "*** Move to: "
	barePatchEndOfFile   = "*** End of File"
)

/**
 * @brief 让 Chat Completions 上游直接以补丁文本作为 apply_patch 参数时仍能还原调用
 * @details 部分兼容上游不按 {"input":...} 包装参数。只接受语法完整的补丁，
 * 其余交回转换器按无效参数失败；转换错误由流状态向上传播，因此 Reject 不另作记录。
 */
type bareApplyPatchHandler struct{}

var _ translatorcommon.ChatApplyPatchHandler = bareApplyPatchHandler{}

/**
 * @brief 判断已收到的参数是否仍可能续成裸补丁
 * @param raw 已累积的参数文本
 * @return 仅含空白、或仍与补丁首行一致时为 true
 */
func (bareApplyPatchHandler) CanBeBarePrefix(raw string) bool {
	trimmed := strings.TrimLeft(raw, " \t\r\n")
	rest, found := strings.CutPrefix(trimmed, barePatchBegin)
	if !found {
		return strings.HasPrefix(barePatchBegin, trimmed)
	}
	return rest == "" || rest[0] == '\n' || rest[0] == '\r'
}

/**
 * @brief 校验裸补丁语法并包装成 apply_patch 的 JSON 参数
 * @param raw 完整的参数文本
 * @return 形如 {"input":"..."} 的参数；校验失败时为空
 * @return 补丁首尾标记、文件操作与各段内容均完整时为 true
 */
func (bareApplyPatchHandler) RecoverBare(raw string) (string, bool) {
	patch := strings.TrimSpace(raw)
	if !utf8.ValidString(patch) || !validBarePatch(patch) {
		return "", false
	}
	return applypatch.WrapInput(patch), true
}

/**
 * @brief 满足转换器接口；失败原因已由 ToolInputError 传播，补丁正文不写日志
 * @param _ 拒绝原因
 * @param _ 被拒绝的参数文本
 */
func (bareApplyPatchHandler) Reject(error, string) {}

/**
 * @brief 裸补丁中当前文件操作的解析进度
 */
type barePatchSection struct {
	op      string ///< 当前文件操作的行前缀；空表示尚未出现文件操作
	hasBody bool   ///< 已有内容行
	moved   bool   ///< 已出现 Move to
	inHunk  bool   ///< 已进入更新块
	hunkSet bool   ///< 当前更新块已有内容行
	atEOF   bool   ///< 已出现 End of File
}

/**
 * @brief 判断当前文件操作能否在此处结束
 * @return 新增与更新缺少内容、或最后一个更新块为空时为 false
 */
func (s barePatchSection) closable() bool {
	switch s.op {
	case barePatchAdd:
		return s.hasBody
	case barePatchUpdate:
		return s.hasBody && s.hunkSet
	default:
		return true
	}
}

/**
 * @brief 校验 Codex apply_patch 补丁的完整语法
 * @param patch 已去除首尾空白的补丁文本
 * @return 至少含一个完整文件操作且每行都合法时为 true
 */
func validBarePatch(patch string) bool {
	lines := strings.Split(patch, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	last := len(lines) - 1
	if last < 2 || lines[0] != barePatchBegin || lines[last] != barePatchEnd {
		return false
	}
	var section barePatchSection
	sawEnvironment := false
	for _, line := range lines[1:last] {
		if strings.HasPrefix(line, "***") {
			switch {
			case barePatchHeader(line, barePatchEnvironment):
				if section.op != "" || sawEnvironment {
					return false
				}
				sawEnvironment = true
			case barePatchHeader(line, barePatchMove):
				if section.op != barePatchUpdate || section.moved || section.inHunk {
					return false
				}
				section.moved = true
			case line == barePatchEndOfFile:
				if !section.hunkSet || section.atEOF {
					return false
				}
				section.atEOF = true
			default:
				if !section.closable() {
					return false
				}
				section = barePatchSection{}
				for _, op := range []string{barePatchAdd, barePatchDelete, barePatchUpdate} {
					if barePatchHeader(line, op) {
						section.op = op
					}
				}
				if section.op == "" {
					return false
				}
			}
			continue
		}
		switch {
		case section.op == barePatchAdd && strings.HasPrefix(line, "+"):
			section.hasBody = true
		case section.op != barePatchUpdate || section.atEOF:
			return false
		case line == "@@" || strings.HasPrefix(line, "@@ "):
			if section.inHunk && !section.hunkSet {
				return false
			}
			section.inHunk, section.hunkSet = true, false
		case line != "" && strings.ContainsRune("+- ", rune(line[0])):
			section.inHunk, section.hunkSet, section.hasBody = true, true, true
		default:
			return false
		}
	}
	return section.op != "" && section.closable()
}

/**
 * @brief 判断补丁指令行是否带有非空参数
 * @param line 补丁行
 * @param prefix 指令前缀，含结尾空格
 * @return 前缀匹配且其后不是空白时为 true
 */
func barePatchHeader(line, prefix string) bool {
	value, found := strings.CutPrefix(line, prefix)
	return found && strings.TrimSpace(value) != ""
}
