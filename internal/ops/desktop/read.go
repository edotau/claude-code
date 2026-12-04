package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
)

// Server omits environment values so callers can render the view without exposing them.
type Server struct {
	Name     string   `json:"name"`
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	EnvNames []string `json:"env_names"`
}

type View struct {
	Servers []Server `json:"servers"`
}

type document struct {
	root    map[string]json.RawMessage
	servers map[string]json.RawMessage
}

type snapshot struct {
	data   []byte
	mode   os.FileMode
	exists bool
}

// Read leaves opaque keys in the file; only the names-only projection crosses the rendering boundary.
func Read(path string) (View, error) {
	s, err := load(path)
	if err != nil {
		return View{}, err
	}
	doc, err := decode(s.data)
	if err != nil {
		return View{}, err
	}
	return doc.view()
}

func load(path string) (out snapshot, err error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot{data: []byte("{}\n"), mode: 0o600}, nil
	}
	if err != nil {
		return snapshot{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return snapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return snapshot{}, errors.New("desktop: config is not a regular file")
	}
	data, err := io.ReadAll(file)
	return snapshot{data: data, mode: info.Mode().Perm(), exists: true}, err
}

func object(data []byte) (map[string]json.RawMessage, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(data, &result); err != nil || result == nil {
		return nil, errors.New("desktop: expected a JSON object")
	}
	return result, nil
}

func decode(data []byte) (document, error) {
	root, err := object(data)
	if err != nil {
		return document{}, err
	}
	servers := map[string]json.RawMessage{}
	if raw, ok := root["mcpServers"]; ok {
		servers, err = object(raw)
		if err != nil {
			return document{}, errors.New("desktop: mcpServers must be a JSON object")
		}
	}
	return document{root: root, servers: servers}, nil
}

func (doc document) view() (View, error) {
	out := View{Servers: []Server{}}
	for _, name := range slices.Sorted(maps.Keys(doc.servers)) {
		server, err := serverView(name, doc.servers[name])
		if err != nil {
			return View{}, err
		}
		out.Servers = append(out.Servers, server)
	}
	return out, nil
}

func serverView(name string, raw []byte) (Server, error) {
	fields, err := object(raw)
	if err != nil {
		return Server{}, errors.New("desktop: MCP entry must be a JSON object")
	}
	out := Server{Name: name, Args: []string{}, EnvNames: []string{}}
	if raw, ok := fields["command"]; ok {
		if err := json.Unmarshal(raw, &out.Command); err != nil {
			return Server{}, errors.New("desktop: MCP command must be a string")
		}
	}
	if raw, ok := fields["args"]; ok {
		if err := json.Unmarshal(raw, &out.Args); err != nil {
			return Server{}, errors.New("desktop: MCP args must be strings")
		}
	}
	if raw, ok := fields["env"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		env, err := object(raw)
		if err != nil {
			return Server{}, errors.New("desktop: MCP env must be a JSON object")
		}
		out.EnvNames = slices.Sorted(maps.Keys(env))
	}
	return out, nil
}
