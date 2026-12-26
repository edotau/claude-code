package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"
)

// readClient relays the client's lines in order, and closes the own login's side when the client goes away.
func (b *agyBridge) readClient(ctx context.Context, src io.Reader) {
	eachLine(src, func(line []byte) {
		var m acpMessage
		if json.Unmarshal(line, &m) != nil {
			return
		}
		if m.Method == "" {
			b.answerSide(m)
			return
		}
		b.fromClient(ctx, m)
	})
	_ = b.own.in.Close()
}

func (b *agyBridge) answerSide(m acpMessage) {
	b.mu.Lock()
	ask, ok := b.asked[string(m.ID)]
	delete(b.asked, string(m.ID))
	b.mu.Unlock()
	if ok {
		m.ID = ask.id
		_ = ask.side.send(m)
	}
}

func (b *agyBridge) fromClient(ctx context.Context, m acpMessage) {
	var params map[string]any
	_ = json.Unmarshal(m.Params, &params)
	id, _ := params["sessionId"].(string)
	side := b.sideOf(id)
	switch m.Method {
	case "initialize":
		go b.openRouted(ctx, m.Params)
	case "session/new", "session/load", "session/resume", "session/fork":
		b.mu.Lock()
		b.opening[string(m.ID)] = params
		b.mu.Unlock()
	case "session/set_mode":
		b.keepMode(id, params["modeId"])
	case "session/set_model", "session/set_config_option":
		if params["configId"] == "mode" {
			b.keepMode(id, params["value"])
		}
		key := modelKey(m.Method, params)
		if key == "" {
			break
		}
		moved, err := b.pickModel(ctx, id, params, key)
		if err != nil {
			b.fail(m.ID, err.Error())
			return
		}
		side = moved
		m.Params, _ = json.Marshal(params)
	}
	b.forward(side, m)
}

func (b *agyBridge) forward(side *agySide, m acpMessage) {
	if len(m.ID) > 0 {
		b.mu.Lock()
		b.waiting[string(m.ID)] = side
		b.mu.Unlock()
	}
	if err := side.send(m); err != nil && len(m.ID) > 0 {
		b.mu.Lock()
		delete(b.waiting, string(m.ID))
		b.mu.Unlock()
		b.fail(m.ID, side.name+" side: "+err.Error())
	}
}

// modelKey names the parameter that holds a model id, or "" for another option.
func modelKey(method string, params map[string]any) string {
	switch {
	case method == "session/set_model":
		return "modelId"
	case params["configId"] == "model":
		return "value"
	}
	return ""
}

func (b *agyBridge) sideOf(id string) *agySide {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.sessions[id]; s != nil {
		return s.side
	}
	return b.own
}

func (b *agyBridge) keepMode(id string, mode any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.sessions[id]; s != nil {
		s.mode, _ = mode.(string)
	}
}

// pickModel moves the session to the side that serves the named model and puts that side's own id in params.
func (b *agyBridge) pickModel(ctx context.Context, id string, params map[string]any, key string) (*agySide, error) {
	model, _ := params[key].(string)
	target := b.own
	if strings.HasPrefix(model, unifiedModelPrefix) {
		if b.routed == nil {
			return nil, fmt.Errorf("%s: the Databricks side is not running", model)
		}
		target = b.routed
		b.mu.Lock()
		native, ok := target.models.ids[model]
		b.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("%s: Databricks does not list this model", model)
		}
		params[key] = native
	}
	b.mu.Lock()
	s := b.sessions[id]
	b.mu.Unlock()
	if s == nil || s.side == target {
		return target, nil
	}
	return target, b.move(ctx, id, s, target)
}

// move closes the session on its side and resumes it on target from the store both share; a failure resumes it back.
func (b *agyBridge) move(ctx context.Context, id string, s *agySession, target *agySide) error {
	from, open := s.side, maps.Clone(s.params)
	open["sessionId"] = id
	if _, err := b.call(ctx, from, "session/close", map[string]any{"sessionId": id}); err != nil {
		return err
	}
	if _, err := b.call(ctx, target, "session/resume", open); err != nil {
		if _, back := b.call(ctx, from, "session/resume", open); back != nil {
			return fmt.Errorf("%w; and the session did not reopen: %w", err, back)
		}
		return err
	}
	b.mu.Lock()
	s.side = target
	mode := s.mode
	b.mu.Unlock()
	if mode == "" {
		return nil
	}
	_, err := b.call(ctx, target, "session/set_mode", map[string]any{"sessionId": id, "modeId": mode})
	return err
}

// openRouted starts the Databricks side's protocol and reads its model list from a session it closes again.
func (b *agyBridge) openRouted(ctx context.Context, params json.RawMessage) {
	defer close(b.ready)
	if b.routed == nil {
		return
	}
	if _, err := b.call(ctx, b.routed, "initialize", params); err != nil {
		return
	}
	raw, err := b.call(ctx, b.routed, "session/new", map[string]any{"cwd": os.TempDir(), "mcpServers": []any{}})
	if err != nil {
		return
	}
	var res map[string]any
	if json.Unmarshal(raw, &res) != nil {
		return
	}
	b.learn(b.routed, res)
	_, _ = b.call(ctx, b.routed, "session/close", map[string]any{"sessionId": res["sessionId"]})
}

// pump relays one side's lines to the client; when the side ends, the requests it still owed fail.
func (b *agyBridge) pump(s *agySide, src io.Reader) {
	eachLine(src, func(line []byte) {
		var m acpMessage
		if json.Unmarshal(line, &m) == nil {
			b.fromSide(s, m)
		}
	})
	close(s.ended)
	b.mu.Lock()
	var owed []string
	for id, side := range b.waiting {
		if side == s {
			owed = append(owed, id)
			delete(b.waiting, id)
		}
	}
	b.mu.Unlock()
	for _, id := range owed {
		b.fail(json.RawMessage(id), s.name+" side ended")
	}
}

func (b *agyBridge) fromSide(s *agySide, m acpMessage) {
	switch {
	case m.Method == "":
		b.mu.Lock()
		answer := b.calls[string(m.ID)]
		b.mu.Unlock()
		if answer != nil {
			answer <- m
			return
		}
		b.finish(s, m)
	case len(m.ID) > 0:
		b.mu.Lock()
		b.next++
		id := strconv.Itoa(b.next)
		b.asked[id] = agyAsk{side: s, id: m.ID}
		b.mu.Unlock()
		m.ID = json.RawMessage(id)
		b.reply(m)
	default:
		m.Params = b.mergeUpdate(s, m.Params)
		b.reply(m)
	}
}

// finish records a session that opened and answers the client with the merged model list.
func (b *agyBridge) finish(s *agySide, m acpMessage) {
	b.mu.Lock()
	opened := b.opening[string(m.ID)]
	delete(b.opening, string(m.ID))
	delete(b.waiting, string(m.ID))
	b.mu.Unlock()
	var res map[string]any
	if len(m.Error) > 0 || json.Unmarshal(m.Result, &res) != nil || (res["configOptions"] == nil && res["models"] == nil) {
		b.reply(m)
		return
	}
	if opened != nil {
		id, _ := res["sessionId"].(string)
		if id == "" {
			id, _ = opened["sessionId"].(string)
		}
		b.mu.Lock()
		b.sessions[id] = &agySession{side: s, params: opened}
		b.mu.Unlock()
	}
	b.merge(s, res)
	if raw, err := json.Marshal(res); err == nil {
		m.Result = raw
	}
	b.reply(m)
}

func (b *agyBridge) mergeUpdate(s *agySide, raw json.RawMessage) json.RawMessage {
	if !strings.Contains(string(raw), `"configOptions"`) {
		return raw
	}
	var params map[string]any
	if json.Unmarshal(raw, &params) != nil {
		return raw
	}
	update, _ := params["update"].(map[string]any)
	if update == nil || update["configOptions"] == nil {
		return raw
	}
	b.merge(s, update)
	out, err := json.Marshal(params)
	if err != nil {
		return raw
	}
	return out
}

// merge gives doc both sides' models, the own login's first, and names the current one as the list does.
func (b *agyBridge) merge(s *agySide, doc map[string]any) {
	select {
	case <-b.ready:
	case <-time.After(agyRoutedWait):
	}
	b.learn(s, doc)
	b.mu.Lock()
	defer b.mu.Unlock()
	var routed agyModels
	if b.routed != nil {
		routed = b.routed.models
	}
	if opt := modelOption(doc); opt != nil {
		opt["options"] = append(append([]any{}, b.own.models.options...), routed.options...)
		opt["currentValue"] = b.mergedID(s, opt["currentValue"])
	}
	if list, _ := doc["models"].(map[string]any); list != nil {
		list["availableModels"] = append(append([]any{}, b.own.models.list...), routed.list...)
		list["currentModelId"] = b.mergedID(s, list["currentModelId"])
	}
}

func (b *agyBridge) mergedID(s *agySide, id any) any {
	if text, ok := id.(string); ok && s == b.routed {
		return routedModelID(text)
	}
	return id
}

// routedModelID is a Databricks model's id in the merged list, spelled as its serving endpoint is.
func routedModelID(id string) string {
	return unifiedModelPrefix + strings.ReplaceAll(id, ".", "-")
}

func modelOption(doc map[string]any) map[string]any {
	opts, _ := doc["configOptions"].([]any)
	for _, o := range opts {
		if opt, _ := o.(map[string]any); opt != nil && opt["id"] == "model" {
			return opt
		}
	}
	return nil
}

// learn keeps the models a side lists in doc, under their merged ids for the Databricks side.
func (b *agyBridge) learn(s *agySide, doc map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.models.ids == nil {
		s.models.ids = map[string]string{}
	}
	if opt := modelOption(doc); opt != nil {
		if rows, _ := opt["options"].([]any); len(rows) > 0 {
			s.models.options = b.rows(s, rows, "value")
		}
	}
	if list, _ := doc["models"].(map[string]any); list != nil {
		if rows, _ := list["availableModels"].([]any); len(rows) > 0 {
			s.models.list = b.rows(s, rows, "modelId")
		}
	}
}

// rows renames a Databricks side's rows and drops agy's own orchestrator entry, which is no served model.
func (b *agyBridge) rows(s *agySide, rows []any, key string) []any {
	if s != b.routed {
		return rows
	}
	var out []any
	for _, r := range rows {
		row, _ := r.(map[string]any)
		id, _ := row[key].(string)
		if id == "" || strings.Contains(id, "orchestrator") {
			continue
		}
		merged := routedModelID(id)
		s.models.ids[merged] = id
		row = maps.Clone(row)
		row[key], row["name"] = merged, merged
		out = append(out, row)
	}
	return out
}
