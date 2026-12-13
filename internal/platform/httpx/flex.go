package httpx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// FlexInt64 decodes int64 fields that Databricks REST APIs emit as numbers, quoted integers, or null.
type FlexInt64 int64

func (f FlexInt64) Int64() int64 {
	return int64(f)
}

func (f FlexInt64) MarshalJSON() ([]byte, error) {
	return strconv.AppendInt(nil, int64(f), 10), nil
}

func (f *FlexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	raw := string(trimmed)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		if bytes.IndexByte(trimmed[1:len(trimmed)-1], '\\') < 0 {
			raw = string(trimmed[1 : len(trimmed)-1])
		} else if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("flex int64: %w", err)
		}
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("flex int64: %w", err)
	}
	*f = FlexInt64(val)
	return nil
}
