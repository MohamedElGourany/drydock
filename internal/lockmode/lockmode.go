// Package lockmode knows the eight lock modes of PostgreSQL tables and which of
// them exclude each other. A test asks a real server about all 64 pairs.
package lockmode

import "strings"

// Mode is a lock mode. A higher number does not always mean a stronger lock, but
// the order is that of the PostgreSQL manual.
type Mode int

const (
	None Mode = iota
	AccessShare
	RowShare
	RowExclusive
	ShareUpdateExclusive
	Share
	ShareRowExclusive
	Exclusive
	AccessExclusive
)

var names = [...]string{"", "ACCESS SHARE", "ROW SHARE", "ROW EXCLUSIVE", "SHARE UPDATE EXCLUSIVE", "SHARE", "SHARE ROW EXCLUSIVE", "EXCLUSIVE", "ACCESS EXCLUSIVE"}

// conflicts lists for each mode the modes that it cannot be held together with.
var conflicts = [...][]Mode{
	AccessShare:          {AccessExclusive},
	RowShare:             {Exclusive, AccessExclusive},
	RowExclusive:         {Share, ShareRowExclusive, Exclusive, AccessExclusive},
	ShareUpdateExclusive: {ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive},
	Share:                {RowExclusive, ShareUpdateExclusive, ShareRowExclusive, Exclusive, AccessExclusive},
	ShareRowExclusive:    {RowExclusive, ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive},
	Exclusive:            {RowShare, RowExclusive, ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive},
	AccessExclusive:      {AccessShare, RowShare, RowExclusive, ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive},
}

// All returns the modes in order.
func All() []Mode {
	return []Mode{AccessShare, RowShare, RowExclusive, ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive}
}

// Conflicts tells if one session has to wait while another holds the other mode.
func (m Mode) Conflicts(other Mode) bool {
	for _, c := range conflicts[m] {
		if c == other {
			return true
		}
	}
	return false
}

// BlocksReads tells if a SELECT has to wait.
func (m Mode) BlocksReads() bool { return m.Conflicts(AccessShare) }

// BlocksWrites tells if INSERT, UPDATE and DELETE have to wait.
func (m Mode) BlocksWrites() bool { return m.Conflicts(RowExclusive) }

func (m Mode) String() string { return names[m] }

// MarshalText writes the name, for JSON.
func (m Mode) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

// UnmarshalText reads a name.
func (m *Mode) UnmarshalText(text []byte) error {
	*m = None
	for i, name := range names {
		if name == string(text) {
			*m = Mode(i)
		}
	}
	return nil
}

// Parse reads a mode as pg_locks writes it, such as AccessShareLock.
func Parse(name string) Mode {
	name = strings.TrimSuffix(name, "Lock")
	for i, n := range names {
		if i > 0 && strings.EqualFold(strings.ReplaceAll(n, " ", ""), name) {
			return Mode(i)
		}
	}
	return None
}
