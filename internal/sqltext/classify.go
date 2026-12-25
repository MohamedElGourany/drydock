package sqltext

import (
	"slices"
	"strings"
)

// startsWith compares the first words. "*" matches any word.
func startsWith(words []string, pattern string) bool {
	want := strings.Fields(pattern)
	if len(words) < len(want) {
		return false
	}
	for i, w := range want {
		if w != "*" && words[i] != w {
			return false
		}
	}
	return true
}

func startsWithAny(words []string, patterns ...string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return startsWith(words, p) })
}

// Transaction is what a statement does to the transaction around it.
type Transaction int

const (
	NoControl Transaction = iota
	Begins
	Ends
	// Inside is SAVEPOINT and the like.
	Inside
)

// TransactionControl recognizes BEGIN, COMMIT and their relatives.
func TransactionControl(text string) Transaction {
	words := Words(text, 3)
	switch {
	case startsWithAny(words, "BEGIN", "START TRANSACTION"):
		return Begins
	case startsWithAny(words, "ROLLBACK TO", "ROLLBACK * TO", "SAVEPOINT", "RELEASE"):
		return Inside
	case startsWithAny(words, "COMMIT", "END", "ROLLBACK", "ABORT", "PREPARE TRANSACTION"):
		return Ends
	}
	return NoControl
}

// OutsideTransaction tells if the server refuses to run a statement in a
// transaction block. A mistake here is noticed when the statement runs, as the
// server then says so.
func OutsideTransaction(text string) bool {
	words := Words(text, 0)
	switch {
	case startsWithAny(words, "CREATE INDEX CONCURRENTLY", "CREATE UNIQUE INDEX CONCURRENTLY", "DROP INDEX CONCURRENTLY",
		"VACUUM", "CREATE DATABASE", "DROP DATABASE", "CREATE TABLESPACE", "DROP TABLESPACE", "ALTER SYSTEM"):
		return true
	case startsWith(words, "REINDEX"):
		return slices.Contains(words, "CONCURRENTLY") || startsWithAny(words, "REINDEX DATABASE", "REINDEX SYSTEM", "REINDEX SCHEMA")
	case startsWith(words, "ALTER TABLE"):
		i := slices.Index(words, "DETACH")
		return i > 0 && slices.Contains(words[i:], "CONCURRENTLY")
	case startsWith(words, "CLUSTER"):
		return len(words) == 1
	}
	return false
}

// BeyondDatabase explains why a statement reaches out of the database it runs in,
// or returns "". On a server that belongs to someone, such statements are refused.
// This is a seat belt, not a sandbox: a DO block can hide anything.
func BeyondDatabase(text string) string {
	words := Words(text, 0)
	switch {
	case startsWithAny(words, "CREATE DATABASE", "DROP DATABASE", "ALTER DATABASE"):
		return "it changes databases of the server"
	case startsWithAny(words, "CREATE ROLE", "DROP ROLE", "ALTER ROLE", "CREATE USER", "DROP USER", "ALTER USER", "CREATE GROUP", "DROP GROUP", "ALTER GROUP", "REASSIGN OWNED", "DROP OWNED"):
		if startsWithAny(words, "* USER MAPPING") {
			return ""
		}
		return "roles belong to the whole server"
	case startsWithAny(words, "CREATE TABLESPACE", "DROP TABLESPACE", "ALTER TABLESPACE", "ALTER SYSTEM"):
		return "it changes the whole server"
	case startsWith(words, "COPY") && !copiesFromStdin(text) && !slices.Contains(words, "STDOUT"):
		return "it reads or writes files on the server, or runs a program there"
	case startsWithAny(words, "CREATE SUBSCRIPTION", "ALTER SUBSCRIPTION", "DROP SUBSCRIPTION"):
		return "it connects to another server"
	}
	return ""
}
