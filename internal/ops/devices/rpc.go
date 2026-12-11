package devices

import (
	"encoding/json"
	"net/http"
	"sync"
	"unicode/utf8"
)

// maxReplies bounds the drive dedup table; an id older than this re-runs, so clients retry promptly.
const maxReplies = 512

// replies remembers drive results by principal and request id so a reconnect never runs the same work twice.
type replies struct {
	mu    sync.Mutex
	done  map[string]RPCResponse
	order []string
}

func (s *Server) rpc(w http.ResponseWriter, r *http.Request, caller admission) {
	var request RPCRequest
	if !decodeOne(w, r, 1<<20, &request) {
		return
	}
	method, ok := s.config.Methods[request.Method]
	switch {
	case request.Schema != Schema:
		fail(w, http.StatusBadRequest, "bad_request", "unsupported RPC schema")
	case !ok:
		writeJSON(w, http.StatusOK, rpcError(request.ID, "unknown_method", "unknown method "+request.Method))
	case method.Drive && !caller.scope.Allows(Drive):
		writeJSON(w, http.StatusForbidden, rpcError(request.ID, "scope", "this device has view scope"))
	case method.Drive && !validRequestID(request.ID):
		fail(w, http.StatusBadRequest, "bad_request", "drive methods need a request id of 1 to 128 characters")
	case method.Drive:
		writeJSON(w, http.StatusOK, s.calls.once(caller.key+"\x00"+request.ID, func() RPCResponse {
			return s.call(r, request, method)
		}))
	default:
		writeJSON(w, http.StatusOK, s.call(r, request, method))
	}
}

// call scrubs the whole encoded result; the replacement text keeps the JSON valid.
func (s *Server) call(r *http.Request, request RPCRequest, method Method) RPCResponse {
	result, err := method.Call(r.Context(), request.Params)
	if err != nil {
		return rpcError(request.ID, "failed", s.scrubber.String(err.Error()))
	}
	data, err := json.Marshal(result)
	if err != nil {
		return rpcError(request.ID, "failed", "could not encode the result")
	}
	clean := s.scrubber.String(string(data))
	if !json.Valid([]byte(clean)) {
		return rpcError(request.ID, "failed", "the result could not be scrubbed safely")
	}
	return RPCResponse{Schema: Schema, ID: request.ID, OK: true, Result: json.RawMessage(clean)}
}

// once holds the lock across the call: drive calls are rare, and serializing them closes the duplicate-start race.
func (c *replies) once(key string, run func() RPCResponse) RPCResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if done, ok := c.done[key]; ok {
		return done
	}
	response := run()
	c.done[key] = response
	c.order = append(c.order, key)
	if len(c.order) > maxReplies {
		delete(c.done, c.order[0])
		c.order = c.order[1:]
	}
	return response
}

func rpcError(id, code, message string) RPCResponse {
	return RPCResponse{
		Schema: Schema, ID: id, Error: &Error{Schema: Schema, Code: code, Message: message},
	}
}

func validRequestID(id string) bool {
	return id != "" && len(id) <= 128 && utf8.ValidString(id)
}
