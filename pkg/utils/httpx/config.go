package httpx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// DecodeConfigJSON 在整量写入前区分缺失、null 与显式零值。
// 保留旧客户端的 Content-Type 和扩展字段兼容性，错误中不输出请求内容。
func DecodeConfigJSON(r io.Reader, dst any, required ...string) error {
	return decodeConfig(r, dst, required, nil)
}

// DecodeACLJSON 校验用户列表，防止 null 用户被忽略或缺失的开关被解释为禁用。
// 直接向 Proxy 下发时额外要求 revision。
func DecodeACLJSON(r io.Reader, dst any, required ...string) error {
	return decodeConfig(r, dst, append(required, "enabled", "users"), func(fields map[string]json.RawMessage) error {
		if string(fields["expected_revision"]) == "null" {
			return fmt.Errorf("invalid expected_revision")
		}
		var users []json.RawMessage
		if err := json.Unmarshal(fields["users"], &users); err != nil {
			return fmt.Errorf("invalid ACL users")
		}
		for i, u := range users {
			if _, err := configFields(u, []string{"name", "enabled"}); err != nil {
				return fmt.Errorf("invalid ACL user %d: %w", i, err)
			}
		}
		return nil
	})
}

func decodeConfig(r io.Reader, dst any, required []string, check func(map[string]json.RawMessage) error) error {
	if r == nil {
		return fmt.Errorf("missing configuration body")
	}
	dec := json.NewDecoder(r)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("invalid configuration JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("trailing data in configuration JSON")
	}
	fields, err := configFields(raw, required)
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(fields); err != nil {
			return err
		}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid configuration field type")
	}
	return nil
}

// 输入已验证为单个 JSON 值。按 token 检查同名字段，避免后一个值覆盖前一个。
func configFields(raw json.RawMessage, required []string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if opening, err := dec.Token(); err != nil || opening != json.Delim('{') {
		return nil, fmt.Errorf("expected configuration object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("invalid configuration field")
		}
		key = strings.ToLower(key)
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("duplicate configuration field")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("invalid configuration value")
		}
		fields[key] = value
	}
	for _, key := range required {
		if v, ok := fields[key]; !ok || string(v) == "null" {
			return nil, fmt.Errorf("missing configuration field %s", key)
		}
	}
	return fields, nil
}
