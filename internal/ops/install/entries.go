package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// member is one key of a JSON object with its value's bytes exactly as the file has them.
type member struct {
	key string
	val json.RawMessage
}

// errLayout means an edit could not leave the rest of the file byte for byte as the owner has it.
var errLayout = errors.New("settings.json layout cannot be reproduced")

// members reads an object's members in file order.
func members(raw []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errLayout
	}
	var out []member
	for dec.More() {
		t, err := dec.Token()
		key, isKey := t.(string)
		if err != nil || !isKey {
			return nil, errLayout
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, errLayout
		}
		out = append(out, member{key, val})
	}
	return out, nil
}

// elements reads an array's elements in file order.
func elements(raw []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errLayout
	}
	return out, nil
}

// encode is v as JSON without the HTML escaping encoding/json adds by default; unit "" keeps it on one line.
func encode(v any, prefix, unit string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, unit)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// writeObject lays members out one a line at depth, each value's bytes untouched.
func writeObject(ms []member, unit string, depth int) []byte {
	if len(ms) == 0 {
		return []byte("{}")
	}
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, m := range ms {
		b.WriteString(strings.Repeat(unit, depth+1))
		b.Write(encode(m.key, "", ""))
		b.WriteString(": ")
		b.Write(m.val)
		if i < len(ms)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(strings.Repeat(unit, depth))
	b.WriteByte('}')
	return b.Bytes()
}

// writeArray lays elements out one a line at depth, each element's bytes untouched.
func writeArray(es []json.RawMessage, unit string, depth int) []byte {
	if len(es) == 0 {
		return []byte("[]")
	}
	var b bytes.Buffer
	b.WriteString("[\n")
	for i, e := range es {
		b.WriteString(strings.Repeat(unit, depth+1))
		b.Write(e)
		if i < len(es)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(strings.Repeat(unit, depth))
	b.WriteByte(']')
	return b.Bytes()
}

// indentUnit is the whitespace the file indents one level with, read off its first member.
func indentUnit(raw []byte) string {
	open := bytes.IndexByte(raw, '{')
	if open < 0 || open+1 >= len(raw) || raw[open+1] != '\n' {
		return ""
	}
	rest := raw[open+2:]
	return string(rest[:len(rest)-len(bytes.TrimLeft(rest, " \t"))])
}

// hookDoc is a settings.json opened for an edit of its hooks block alone.
type hookDoc struct {
	unit  string
	top   []member
	hooks []member
	at    int
	tail  []byte
}

// openHooks parses raw and proves that writing it back unchanged gives the same bytes; otherwise errLayout.
func openHooks(raw []byte) (hookDoc, error) {
	body := bytes.TrimRight(raw, " \t\r\n")
	d := hookDoc{unit: indentUnit(raw), at: -1, tail: raw[len(body):]}
	top, err := members(body)
	if err != nil || d.unit == "" || !bytes.Equal(writeObject(top, d.unit, 0), body) {
		return d, errLayout
	}
	d.top = top
	for i, m := range top {
		if m.key != "hooks" {
			continue
		}
		hooks, err := members(m.val)
		if err != nil || !bytes.Equal(writeObject(hooks, d.unit, 1), m.val) {
			return d, errLayout
		}
		d.hooks, d.at = hooks, i
	}
	return d, nil
}

// bytes writes the document back with its hooks block as edited.
func (d hookDoc) bytes() []byte {
	top := append([]member(nil), d.top...)
	block := member{"hooks", writeObject(d.hooks, d.unit, 1)}
	if d.at < 0 {
		top = append(top, block)
	} else {
		top[d.at] = block
	}
	return append(writeObject(top, d.unit, 0), d.tail...)
}

// add puts the hook binary's group first under event, creating the event when the file has none.
func (d hookDoc) add(event string, group hookGroup) (hookDoc, error) {
	raw := json.RawMessage(encode(group, strings.Repeat(d.unit, 3), d.unit))
	hooks := append([]member(nil), d.hooks...)
	for i, m := range hooks {
		if m.key != event {
			continue
		}
		groups, err := elements(m.val)
		if err != nil || !bytes.Equal(writeArray(groups, d.unit, 2), m.val) {
			return d, errLayout
		}
		hooks[i].val = writeArray(append([]json.RawMessage{raw}, groups...), d.unit, 2)
		d.hooks = hooks
		return d, nil
	}
	d.hooks = append(hooks, member{event, writeArray([]json.RawMessage{raw}, d.unit, 2)})
	return d, nil
}

// drop removes the commands under event that stale names; a group or an event left empty goes with them.
func (d hookDoc) drop(event string, stale func(command string) bool) (hookDoc, error) {
	var hooks []member
	for _, m := range d.hooks {
		if m.key != event {
			hooks = append(hooks, m)
			continue
		}
		groups, err := elements(m.val)
		if err != nil || !bytes.Equal(writeArray(groups, d.unit, 2), m.val) {
			return d, errLayout
		}
		var kept []json.RawMessage
		for _, g := range groups {
			out, err := dropCommands(g, d.unit, stale)
			if err != nil {
				return d, err
			}
			if out != nil {
				kept = append(kept, out)
			}
		}
		if len(kept) > 0 {
			hooks = append(hooks, member{event, writeArray(kept, d.unit, 2)})
		}
	}
	d.hooks = hooks
	return d, nil
}

// dropCommands is one group without its stale commands; nil when none is left.
func dropCommands(group json.RawMessage, unit string, stale func(command string) bool) (json.RawMessage, error) {
	ms, err := members(group)
	if err != nil || !bytes.Equal(writeObject(ms, unit, 3), group) {
		return nil, errLayout
	}
	for i, m := range ms {
		if m.key != "hooks" {
			continue
		}
		cmds, err := elements(m.val)
		if err != nil || !bytes.Equal(writeArray(cmds, unit, 4), m.val) {
			return nil, errLayout
		}
		var kept []json.RawMessage
		for _, c := range cmds {
			var cmd hookCommand
			if json.Unmarshal(c, &cmd) != nil || !stale(cmd.Command) {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			return nil, nil
		}
		ms[i].val = writeArray(kept, unit, 4)
	}
	return writeObject(ms, unit, 3), nil
}

// widen drops the matcher field on any group under event whose commands match predicate.
func (d hookDoc) widen(event string, match func(command string) bool) (hookDoc, error) {
	hooks := append([]member(nil), d.hooks...)
	for i, m := range hooks {
		if m.key != event {
			continue
		}
		groups, err := elements(m.val)
		if err != nil || !bytes.Equal(writeArray(groups, d.unit, 2), m.val) {
			return d, errLayout
		}
		for j, g := range groups {
			updated, err := widenGroup(g, d.unit, match)
			if err != nil {
				return d, err
			}
			groups[j] = updated
		}
		hooks[i].val = writeArray(groups, d.unit, 2)
	}
	d.hooks = hooks
	return d, nil
}

func widenGroup(group json.RawMessage, unit string, match func(command string) bool) (json.RawMessage, error) {
	ms, err := members(group)
	if err != nil || !bytes.Equal(writeObject(ms, unit, 3), group) {
		return nil, errLayout
	}
	matched := false
	for _, m := range ms {
		if m.key != "hooks" {
			continue
		}
		cmds, err := elements(m.val)
		if err != nil {
			return nil, errLayout
		}
		for _, c := range cmds {
			var cmd hookCommand
			if json.Unmarshal(c, &cmd) == nil && match(cmd.Command) {
				matched = true
				break
			}
		}
	}
	if !matched {
		return group, nil
	}
	var kept []member
	for _, m := range ms {
		if m.key != "matcher" {
			kept = append(kept, m)
		}
	}
	return writeObject(kept, unit, 3), nil
}
