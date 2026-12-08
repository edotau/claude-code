package jev

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
)

// OrderedEntry represents a single key-value pair in an OrderedMap.
type OrderedEntry struct {
	Key   string
	Value any
}

// OrderedMap serializes to a JSON object while preserving entry order on the wire.
type OrderedMap []OrderedEntry

// MarshalJSON encodes entries as a JSON object in slice order.
func (m OrderedMap) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, entry := range m {
		if i > 0 {
			buf.WriteByte(',')
		}
		keyBytes, err := json.Marshal(entry.Key)
		if err != nil {
			return nil, fmt.Errorf("jev: marshal key %q: %w", entry.Key, err)
		}
		valBytes, err := json.Marshal(entry.Value)
		if err != nil {
			return nil, fmt.Errorf("jev: marshal value for %q: %w", entry.Key, err)
		}
		buf.Write(keyBytes)
		buf.WriteByte(':')
		buf.Write(valBytes)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// UnmarshalJSON decodes a JSON object while preserving wire key order.
func (m *OrderedMap) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*m = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return errors.New("jev: expected JSON object for OrderedMap")
	}
	entries, err := decodeOrderedEntries(dec)
	if err != nil {
		return err
	}
	*m = entries
	return nil
}

func decodeOrderedEntries(dec *json.Decoder) (OrderedMap, error) {
	var entries OrderedMap
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("jev: expected string key in OrderedMap")
		}
		var val any
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		entries = append(entries, OrderedEntry{Key: key, Value: val})
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("jev: expected closing brace for OrderedMap")
	}
	return entries, nil
}

// Keys returns the keys of the OrderedMap in slice order.
func (m OrderedMap) Keys() []string {
	keys := make([]string, len(m))
	for i, entry := range m {
		keys[i] = entry.Key
	}
	return keys
}

// Registry holds versioned System One question contracts and thresholds.
type Registry struct {
	Schema    int                 `json:"schema"`
	Contracts map[string]Contract `json:"contracts"`
}

// Contract groups named questions and calibrated thresholds for one call site.
type Contract struct {
	Questions  map[string]Question `json:"questions"`
	Thresholds map[string]float64  `json:"thresholds,omitempty"`
}

// LoadRegistry parses and validates a JSON contract registry.
func LoadRegistry(raw []byte) (*Registry, error) {
	var reg Registry
	if err := json.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("jev: decode registry: %w", err)
	}
	if reg.Schema < 1 {
		return nil, fmt.Errorf("jev: invalid registry schema %d", reg.Schema)
	}
	if len(reg.Contracts) == 0 {
		return nil, errors.New("jev: registry must define at least one contract")
	}
	for name, contract := range reg.Contracts {
		if len(contract.Questions) == 0 {
			return nil, fmt.Errorf("jev: contract %q must define at least one question", name)
		}
		for k, v := range contract.Thresholds {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("jev: contract %q threshold %q is non-finite", name, k)
			}
		}
	}
	return &reg, nil
}

// Threshold looks up key in Thresholds and returns fallback when absent.
func (c Contract) Threshold(key string, fallback float64) float64 {
	if v, ok := c.Thresholds[key]; ok {
		return v
	}
	return fallback
}

// Question looks up a question by id in the contract.
func (c Contract) Question(id string) (Question, bool) {
	q, ok := c.Questions[id]
	return q, ok
}

// PermuteChoice clones q and reverses choice option order into an OrderedMap for order-sensitivity checks.
func PermuteChoice(q Question) Question {
	out := q
	if q.Type != "choice" || q.Criteria == nil {
		return out
	}
	switch c := q.Criteria.(type) {
	case OrderedMap:
		out.Criteria = reverseOrderedMap(c)
	case *OrderedMap:
		if c != nil {
			out.Criteria = reverseOrderedMap(*c)
		}
	case map[string]any:
		keys := make([]string, 0, len(c))
		for k := range c {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		slices.Reverse(keys)
		rev := make(OrderedMap, len(keys))
		for i, k := range keys {
			rev[i] = OrderedEntry{Key: k, Value: c[k]}
		}
		out.Criteria = rev
	case json.RawMessage:
		var om OrderedMap
		if err := json.Unmarshal(c, &om); err == nil {
			out.Criteria = reverseOrderedMap(om)
		}
	}
	return out
}

func reverseOrderedMap(m OrderedMap) OrderedMap {
	rev := make(OrderedMap, len(m))
	for i := range m {
		rev[i] = m[len(m)-1-i]
	}
	return rev
}
