package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
)

// systemOneRest is the path Pi's System One client appends to a provider base URL.
const systemOneRest = "systemone"

// parseSystemOne matches /p/<provider>/systemone.
func parseSystemOne(path string) (provider string, ok bool) {
	provider, rest, ok := parseRoute(path)
	return provider, ok && provider != "" && rest == systemOneRest
}

// systemOne answers a decision request from Open-Jev, or from the profile's Haiku when Jev cannot answer.
func (r *Router) systemOne(w http.ResponseWriter, in *http.Request, session string) {
	start, backend, why := r.now(), "jev", ""
	sw := &statusWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
	defer func() {
		fmt.Fprintf(r.log, "%s %s %s %d 1 %s call=systemone%s\n", start.Format(time.RFC3339), modelToken(session), backend,
			sw.status, r.now().Sub(start).Round(time.Millisecond), why+errDiag(sw.errBuf))
	}()
	if in.Method != http.MethodPost {
		writeError(sw, http.StatusNotFound, "proxy: unsupported route "+in.Method+" "+in.URL.Path+" (want POST)")
		return
	}
	body, ok := readBody(sw, in)
	if !ok {
		return
	}
	out, err := jev.Forward(in.Context(), body)
	if err != nil {
		if in.Context().Err() != nil { // the client left while Jev worked: no fallback call
			writeError(sw, http.StatusBadGateway, "proxy: classifier: "+err.Error())
			return
		}
		backend, why = models.Haiku, " jev="+jev.Class(err)
		if out, err = r.systemOneFallback(in, session, body); err != nil {
			if up, ok := errors.AsType[*soUpstream](err); ok { // auth, limit and spend refusals keep their own status
				if up.retryAfter != "" {
					sw.Header().Set("Retry-After", up.retryAfter)
				}
				writeJSON(sw, up.status, up.body)
				return
			}
			status := http.StatusBadGateway
			if errors.Is(err, errSystemOneRequest) {
				status = http.StatusBadRequest
			}
			writeError(sw, status, "proxy: classifier: "+err.Error())
			return
		}
	}
	writeJSON(sw, http.StatusOK, out)
}

// soQuestion is one System One question; Criteria is a label map (choice, noul) or a list ordered lowest first (score).
type soQuestion struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria"`
}

// soUpstream is the inner Messages route's own error reply, relayed to the client as it came.
type soUpstream struct {
	status     int
	retryAfter string
	body       []byte
}

func (e *soUpstream) Error() string {
	return fmt.Sprintf("%s fallback: status %d", models.Haiku, e.status)
}

// errSystemOneRequest marks a request the fallback cannot answer as asked: the client's error, not the backend's.
var errSystemOneRequest = errors.New("bad request")

// labels are the question's answer labels with their meanings: a score's labels are its level indexes.
func (q soQuestion) labels() (names []string, meaning map[string]string, err error) {
	switch q.Type {
	case "choice", "noul":
	case "score":
		var levels []string
		if err := json.Unmarshal(q.Criteria, &levels); err != nil || len(levels) == 0 {
			return nil, nil, fmt.Errorf("%w: score criteria must be a list", errSystemOneRequest)
		}
		meaning = make(map[string]string, len(levels))
		for i, l := range levels {
			names = append(names, strconv.Itoa(i))
			meaning[strconv.Itoa(i)] = l
		}
		return names, meaning, nil
	default:
		return nil, nil, fmt.Errorf("%w: question type must be choice, score or noul", errSystemOneRequest)
	}
	if err := json.Unmarshal(q.Criteria, &meaning); err != nil || len(meaning) == 0 {
		return nil, nil, fmt.Errorf("%w: %s criteria must be a label map", errSystemOneRequest, q.Type)
	}
	_, yes := meaning["true"]
	if _, no := meaning["false"]; q.Type != "choice" && (!yes || !no || len(meaning) != 2) {
		return nil, nil, fmt.Errorf("%w: %s criteria must be exactly true and false", errSystemOneRequest, q.Type)
	}
	return slices.Sorted(maps.Keys(meaning)), meaning, nil
}

const systemOnePrompt = "You are a decision model. For every question about the given state, estimate a probability " +
	"for each listed label. Use exactly the listed labels; one question's probabilities sum to 1. " +
	`Answer only JSON: {"<question id>": {"<label>": <probability>, ...}, ...}`

// systemOneMaxTokens caps the fallback's answer.
const systemOneMaxTokens = 1024

// memWriter collects an inner reply so the fallback can read it.
type memWriter struct {
	h   http.Header
	buf bytes.Buffer
}

func (m *memWriter) Header() http.Header         { return m.h }
func (m *memWriter) WriteHeader(int)             {}
func (m *memWriter) Write(b []byte) (int, error) { return m.buf.Write(b) }

// systemOneFallback asks the profile's Haiku the same questions through the Messages route; images need Jev.
func (r *Router) systemOneFallback(in *http.Request, session string, body []byte) ([]byte, error) {
	var req struct {
		State     json.RawMessage       `json:"state"`
		Assets    map[string]any        `json:"assets"`
		Questions map[string]soQuestion `json:"questions"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Questions) == 0 {
		return nil, fmt.Errorf("%w: request body must be JSON with questions", errSystemOneRequest)
	}
	if len(req.Assets) > 0 {
		return nil, fmt.Errorf("%w: jev is unavailable and the %s fallback takes no images", errSystemOneRequest, models.Haiku)
	}
	ids := slices.Sorted(maps.Keys(req.Questions))
	var user strings.Builder
	fmt.Fprintf(&user, "State:\n%s\n\nQuestions:\n", req.State)
	for _, id := range ids {
		q := req.Questions[id]
		names, meaning, err := q.labels()
		if err != nil {
			return nil, fmt.Errorf("question %s: %w", id, err)
		}
		fmt.Fprintf(&user, "- id %q: %s\n", id, q.Instructions)
		for _, n := range names {
			fmt.Fprintf(&user, "  - label %q: %s\n", n, meaning[n])
		}
	}
	msg, _ := json.Marshal(map[string]any{"model": models.Haiku, "max_tokens": systemOneMaxTokens, "system": systemOnePrompt,
		"messages": []map[string]string{{"role": "user", "content": user.String()}}})
	inner := in.Clone(in.Context())
	inner.URL.Path, inner.URL.RawPath, inner.URL.RawQuery = "/p/"+session+"/v1/messages", "", ""
	inner.Header.Del("Accept-Encoding") // the reply is read here, so it must come back plain
	inner.Header.Del("Content-Encoding")
	inner.Header.Set("Content-Type", "application/json")
	inner.TransferEncoding = nil
	inner.Body, inner.ContentLength = io.NopCloser(bytes.NewReader(msg)), int64(len(msg))
	rec := &memWriter{h: http.Header{}}
	sw := &statusWriter{ResponseWriter: rec, rc: http.NewResponseController(rec)}
	r.route(sw, inner, session, false)
	if sw.status != http.StatusOK {
		return nil, &soUpstream{status: sw.status, retryAfter: rec.h.Get("Retry-After"), body: rec.buf.Bytes()}
	}
	return systemOneReply(rec.buf.Bytes(), req.Questions)
}

// systemOneReply turns Haiku's Messages reply into a System One reply; its probabilities are self-reported.
func systemOneReply(reply []byte, qs map[string]soQuestion) ([]byte, error) {
	var got struct {
		Model string `json:"model"`
		Usage struct {
			In  int `json:"input_tokens"`
			Out int `json:"output_tokens"`
		} `json:"usage"`
	}
	text, _, err := adviceText(reply)
	if err != nil || json.Unmarshal(reply, &got) != nil {
		return nil, errors.New(models.Haiku + " fallback: unreadable reply")
	}
	if i, j := strings.Index(text, "{"), strings.LastIndex(text, "}"); i >= 0 && j > i {
		text = text[i : j+1] // a hosted model may fence its JSON
	}
	var probs map[string]map[string]*float64 // a pointer tells a null or missing probability from 0
	if err := json.Unmarshal([]byte(text), &probs); err != nil {
		return nil, errors.New(models.Haiku + " fallback: answer is not the asked JSON")
	}
	answers := make(map[string]any, len(qs))
	for id, q := range qs {
		a, err := soAnswer(q, probs[id])
		if err != nil {
			return nil, fmt.Errorf("%s fallback: question %s: %w", models.Haiku, id, err)
		}
		answers[id] = a
	}
	return json.Marshal(map[string]any{"answers": answers, "model": cmp.Or(got.Model, models.Haiku),
		"usage":    map[string]int{"input_tokens": got.Usage.In, "output_tokens": got.Usage.Out},
		"metadata": map[string]string{"method": "llm_fallback"}})
}

// soAnswer normalizes one question's label probabilities into Open-Jev's answer shape for its type.
func soAnswer(q soQuestion, p map[string]*float64) (map[string]any, error) {
	names, meaning, err := q.labels()
	if err != nil {
		return nil, err
	}
	sum := 0.0
	for _, n := range names {
		v := p[n]
		if v == nil || *v < 0 || *v > 1 {
			return nil, fmt.Errorf("no probability in [0,1] for label %q", n)
		}
		sum += *v
	}
	if sum <= 0 {
		return nil, errors.New("probabilities sum to 0")
	}
	norm, top, expect := make(map[string]float64, len(names)), names[0], 0.0
	for i, n := range names {
		norm[n] = *p[n] / sum
		expect += float64(i) * norm[n]
		if norm[n] > norm[top] {
			top = n
		}
	}
	switch q.Type {
	case "score":
		return map[string]any{"type": "score", "score": expect, "probabilities": norm, "confidence": norm[top], "legend": meaning}, nil
	case "noul":
		return map[string]any{"type": "noul", "noul": norm["true"]}, nil
	}
	return map[string]any{"type": "choice", "choice": top, "probabilities": norm, "confidence": norm[top]}, nil
}
