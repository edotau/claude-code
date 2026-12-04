package servers

// ServerSpec is what one kind of listener is; the package that binds it builds the value in code.
type ServerSpec struct {
	Kind      ServerKind   `json:"kind"`
	Owner     string       `json:"owner"` // Go package that binds it
	Links     []LinkKind   `json:"links"` // where it may bind, in the order it tries
	Bind      string       `json:"bind"`  // address template, such as 127.0.0.1:0 or {state}/run/mask.sock
	Proto     Proto        `json:"proto"`
	Auth      []AuthMethod `json:"auth"`               // every method it accepts; one is enough unless AuthAll
	AuthAll   bool         `json:"auth_all,omitempty"` // every listed method must pass
	Lifetime  Lifetime     `json:"lifetime"`
	StartedBy string       `json:"started_by"`       // the verb or function that starts it
	Record    string       `json:"record,omitempty"` // name of the registered runtime format; empty = none
	Singleton bool         `json:"singleton"`        // one per machine and config directory
}
