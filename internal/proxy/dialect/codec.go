// Package dialect translates model APIs through the neutral msg model.
package dialect

import (
	"io"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// PeekModelStream extracts top-level "model" and "stream" fields from a JSON request object.
func PeekModelStream(body []byte) (string, bool) {
	return shared.PeekModelStream(body)
}

// WithTopLevelModel rewrites only the top-level "model" field when it differs, preserving the rest of body untouched.
func WithTopLevelModel(body []byte, model route.ModelID) []byte {
	return shared.WithTopLevelModel(body, string(model))
}

// Stream interfaces are aliases so codec packages need not import the registry that constructs them.
type StreamDecoder = shared.StreamDecoder
type StreamEncoder = shared.StreamEncoder
type LossReporter = shared.LossReporter

// Codec implements one complete wire, with no registration or network side effects.
type Codec interface {
	Wire() route.Wire
	DecodeRequest([]byte) (msg.Request, loss.Report, error)
	EncodeRequest(msg.Request) ([]byte, loss.Report, error)
	DecodeResponse([]byte) (msg.Response, loss.Report, error)
	EncodeResponse(msg.Response) ([]byte, loss.Report, error)
	NewStreamDecoder(io.Reader) StreamDecoder
	NewStreamEncoder(io.Writer) StreamEncoder
}

// ThinkingFitter is a codec whose wire carries a thinking field that some models take in one shape only.
type ThinkingFitter interface {
	FitThinking(body []byte, mode route.ThinkingMode) ([]byte, loss.Report)
}

// ParamFitter is a codec whose wire carries request fields (sampling, forced tool use) that some models reject.
type ParamFitter interface {
	FitParams(body []byte, mode route.ThinkingMode) ([]byte, loss.Report)
}

// TokenCapper is a codec whose wire names an output-token limit a model may refuse above its own maximum.
type TokenCapper interface {
	CapTokens(body []byte, limit int) ([]byte, loss.Report)
}

// SchemaFitter is a codec whose tool schemas may carry JSON Schema keywords a model rejects.
type SchemaFitter interface {
	DropSchemaKeywords(body []byte, drop []string) ([]byte, loss.Report)
}

// SurfaceFitter is a codec whose wire carries direct-only fields that gateway or serving endpoints reject.
type SurfaceFitter interface {
	FitSurface(body []byte, surface route.Surface) ([]byte, loss.Report)
}

// TranslateRequest does not parse or copy same-wire bytes, including unknown or malformed JSON.
func TranslateRequest(src, dst Codec, raw []byte) ([]byte, loss.Report, error) {
	if src.Wire() == dst.Wire() {
		return raw, loss.Report{}, nil
	}
	req, rep, err := src.DecodeRequest(raw)
	if err != nil {
		return nil, rep, err
	}
	out, enc, err := dst.EncodeRequest(req)
	return out, rep.With(enc.Items...), err
}

// TranslateResponse preserves same-wire responses byte-for-byte, before any decoding.
func TranslateResponse(src, dst Codec, raw []byte, tools ...msg.ToolDef) ([]byte, loss.Report, error) {
	if src.Wire() == dst.Wire() {
		return raw, loss.Report{}, nil
	}
	return recodeResponse(src, dst, raw, tools)
}

// NormalizeResponse decodes a reply and writes it again on its own wire, for a model whose reply shape clients reject.
func NormalizeResponse(c Codec, raw []byte, tools ...msg.ToolDef) ([]byte, loss.Report, error) {
	out, rep, err := recodeResponse(c, c, raw, tools)
	shared.Note(&rep, c.Wire(), "response.content", loss.Degraded, "reply written again in the wire's plain shape")
	return out, rep, err
}

func recodeResponse(src, dst Codec, raw []byte, tools []msg.ToolDef) ([]byte, loss.Report, error) {
	resp, rep, err := src.DecodeResponse(raw)
	if err != nil {
		return nil, rep, err
	}
	out, enc, err := dst.EncodeResponse(withWrittenCall(resp, tools))
	return out, rep.With(enc.Items...), err
}
