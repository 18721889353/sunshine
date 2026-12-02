package errcode

import (
	"errors"
	"strings"
	"unicode"
)

// LocalizeValidationMsg 把 pgv 校验错误文本转中文友好提示。
// 【应用场景】pgv 错误经 gRPC status 传输后错误链已断成字符串，用字符串解析。
// 输入："invalid PlaceMultOrderRequest.MultCouponId: value must be greater than or equal to 1"
// 输出："参数 mult_coupon_id 必须大于等于 1"
// 不匹配时返回原文（不误改其他错误）。
func LocalizeValidationMsg(msg string) string {
	const prefix = "invalid "
	if !strings.HasPrefix(msg, prefix) {
		return msg
	}
	rest := strings.TrimPrefix(msg, prefix)
	rest = strings.TrimPrefix(rest, "key for ")
	colon := strings.IndexByte(rest, ':')
	if colon < 0 {
		return msg
	}
	fieldPart := rest[:colon]
	reason := strings.TrimSpace(rest[colon+1:])
	if i := strings.Index(reason, " | caused by:"); i >= 0 {
		reason = reason[:i] // 内部细节不暴露
	}
	field := fieldPart
	if i := strings.LastIndexByte(fieldPart, '.'); i >= 0 {
		field = fieldPart[i+1:]
	}
	if field == "" {
		return msg
	}
	localized := localizeReason(reason)
	if localized == "" {
		return msg // 未覆盖规则保留原文
	}
	return "参数 " + toSnakeCase(field) + " " + localized
}

// LocalizeValidationError 从仍完整的错误链提取 pgv 错误转中文（错误链未断时用）。
func LocalizeValidationError(err error) string {
	if err == nil {
		return ""
	}
	var ve interface {
		error
		Field() string
		Reason() string
	}
	if !errors.As(err, &ve) || ve.Field() == "" {
		return ""
	}
	localized := localizeReason(ve.Reason())
	if localized == "" {
		return ""
	}
	return "参数 " + toSnakeCase(ve.Field()) + " " + localized
}

// toSnakeCase Go 驼峰 → proto snake_case（MultCouponId → mult_coupon_id）。
func toSnakeCase(s string) string {
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// localizeReason pgv 英文规则 → 中文。精确/前缀匹配，未覆盖返回 ""（保留原文不误译）。
func localizeReason(reason string) string {
	switch {
	case reason == "value must be greater than or equal to 1":
		return "必须大于等于 1"
	case strings.HasPrefix(reason, "value must be greater than or equal to "):
		return "必须大于等于 " + strings.TrimPrefix(reason, "value must be greater than or equal to ")
	case strings.HasPrefix(reason, "value must be less than or equal to "):
		return "必须小于等于 " + strings.TrimPrefix(reason, "value must be less than or equal to ")
	case strings.HasPrefix(reason, "value must be greater than "):
		return "必须大于 " + strings.TrimPrefix(reason, "value must be greater than ")
	case strings.HasPrefix(reason, "value must be less than "):
		return "必须小于 " + strings.TrimPrefix(reason, "value must be less than ")
	case strings.HasPrefix(reason, "value length must be between "):
		return "长度必须在 " + strings.TrimPrefix(reason, "value length must be between ") + " 之间"
	case strings.HasPrefix(reason, "value length must be at least "):
		return "长度至少 " + strings.TrimPrefix(reason, "value length must be at least ")
	case strings.HasPrefix(reason, "value length must be at most "):
		return "长度至多 " + strings.TrimPrefix(reason, "value length must be at most ")
	case strings.HasPrefix(reason, "value must be in list "):
		return "必须是以下值之一：" + strings.TrimPrefix(reason, "value must be in list ")
	case reason == "value is required":
		return "为必填项"
	default:
		return ""
	}
}
