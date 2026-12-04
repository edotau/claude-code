package servers

// ServerSpec is what one kind of listener is; the package that binds it builds the value in code.
type ServerSpec struct {
	Kind       ServerKind   `json:"kind"`
	Owner      string       `json:"owner"` // Go package that binds it
	Links      []LinkKind   `json:"links"` // where it may bind, in the order it tries
	Bind       string       `json:"bind"`  // address template, such as 127.0.0.1:0 or {state}/run/mask.sock
	Proto      Proto        `json:"proto"`
	Auth       []AuthMethod `json:"auth"`               // every method it accepts; one is enough unless AuthAll
	AuthAll    bool         `json:"auth_all,omitempty"` // every listed method must pass
	Lifetime   Lifetime     `json:"lifetime"`
	StartedBy  string       `json:"started_by"`            // the verb or function that starts it
	Record     string       `json:"record,omitempty"`      // name of the registered runtime format; empty = none
	Singleton  bool         `json:"singleton"`             // one per machine and config directory
	SecretsIn  []string     `json:"secrets_in,omitempty"`  // credential kinds a client may send to it
	SecretsOut []string     `json:"secrets_out,omitempty"` // secrets its replies can carry
}

// Accepts reports whether the listener lists the method.
func (s ServerSpec) Accepts(m AuthMethod) bool {
	for _, a := range s.Auth {
		if a == m {
			return true
		}
	}
	return false
}

// Remote reports a listener another machine can reach: one that may bind a tailnet or ssh link.
func (s ServerSpec) Remote() bool {
	for _, l := range s.Links {
		if l == LinkTailnet || l == LinkSSH {
			return true
		}
	}
	return false
}
