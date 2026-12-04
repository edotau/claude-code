package ids

import "strconv"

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

// Hop builds the reference to this dispatch's n-th hop (1-based): "<DispatchID>#h<n>".
func (id DispatchID) Hop(n int) HopRef {
	return HopRef(string(id) + hopMark + strconv.Itoa(n))
}

// Contract returns the id of the contract this dispatch owns; the two are equal by definition.
func (id DispatchID) Contract() ContractID { return ContractID(id) }

// HopRef is "<DispatchID>#h<n>", n 1-based.
type HopRef string

// hopMark separates the dispatch from the hop number.
const hopMark = "#h"

// Dispatch returns the dispatch part.
func (r HopRef) Dispatch() DispatchID {
	d, _, _ := text(r).cutLast(hopMark)
	return DispatchID(d)
}

// N returns the 1-based hop number, or 0 when the reference has none.
func (r HopRef) N() int {
	_, n, _ := text(r).cutLast(hopMark)
	return n.count()
}

// IsValid reports a valid dispatch and a hop number of at least 1.
func (r HopRef) IsValid() bool {
	return r.Dispatch().IsValid() && r.N() > 0
}

// ContractID equals the DispatchID of the contract's owner.
type ContractID string

// Dispatch returns the owner's dispatch id.
func (id ContractID) Dispatch() DispatchID { return DispatchID(id) }

// IsValid reports a valid dispatch id.
func (id ContractID) IsValid() bool { return DispatchID(id).IsValid() }
