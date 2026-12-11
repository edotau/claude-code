package ids

// DispatchID is "<stamp>-<agent>": one launched attempt, unique on one machine.
type DispatchID string

// Stamp returns the launch stamp, or "" when the id is not valid.
func (id DispatchID) Stamp() string {
	if !id.IsValid() {
		return ""
	}
	return string(id[:stampLen])
}

// Agent returns the agent segment, or "" when the id is not valid.
func (id DispatchID) Agent() string {
	if !id.IsValid() {
		return ""
	}
	return string(id[stampLen+1:])
}

// IsValid reports a stamp, a dash and an agent segment of [a-z0-9][a-z0-9._-]{0,63}.
func (id DispatchID) IsValid() bool {
	if len(id) < stampLen+2 || id[stampLen] != '-' {
		return false
	}
	return text(id[:stampLen]).isStamp() && text(id[stampLen+1:]).isName()
}

// Contract returns the id of the contract this dispatch owns; the two are equal by definition.
func (id DispatchID) Contract() ContractID { return ContractID(id) }

// ContractID equals the DispatchID of the contract's owner.
type ContractID string

// Dispatch returns the owner's dispatch id.
func (id ContractID) Dispatch() DispatchID { return DispatchID(id) }

// IsValid reports a valid dispatch id.
func (id ContractID) IsValid() bool { return DispatchID(id).IsValid() }
