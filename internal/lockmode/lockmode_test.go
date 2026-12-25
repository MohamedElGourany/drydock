package lockmode

import (
	"fmt"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// The table above is not taken on trust: for every pair of modes, one session
// takes the first, and another tries to get the second.
func TestConflictsAgreeWithTheServer(t *testing.T) {
	d := pgtest.Database(t, "CREATE TABLE t (a int)")
	holder, other := pgtest.Connect(t, d), pgtest.Connect(t, d)
	for _, held := range All() {
		for _, wanted := range All() {
			pgtest.Run(t, holder, fmt.Sprintf("BEGIN; LOCK TABLE t IN %s MODE", held))
			_, err := other.Exec(pgtest.Context(t), fmt.Sprintf("BEGIN; LOCK TABLE t IN %s MODE NOWAIT", wanted))
			if err != nil && pgwire.Code(err) != "55P03" {
				t.Fatal(err)
			}
			if blocked := err != nil; blocked != held.Conflicts(wanted) || blocked != wanted.Conflicts(held) {
				t.Errorf("%s is held and %s wanted: the server blocks: %v, the table says %v", held, wanted, blocked, held.Conflicts(wanted))
			}
			pgtest.Run(t, other, "ROLLBACK")
			pgtest.Run(t, holder, "ROLLBACK")
		}
	}
}

// Commands take the modes that BlocksReads and BlocksWrites assume.
func TestCommandsNeedTheseModes(t *testing.T) {
	d := pgtest.Database(t, "CREATE TABLE t (a int); INSERT INTO t VALUES (1)")
	c := pgtest.Connect(t, d)
	for sql, want := range map[string]Mode{
		"SELECT * FROM t": AccessShare, "SELECT * FROM t FOR UPDATE": RowShare, "INSERT INTO t VALUES (2)": RowExclusive,
		"UPDATE t SET a = 2": RowExclusive, "DELETE FROM t": RowExclusive,
	} {
		pgtest.Run(t, c, "BEGIN; "+sql)
		r := pgtest.Run(t, c, "SELECT mode FROM pg_locks WHERE pid = pg_backend_pid() AND relation = 't'::regclass")
		pgtest.Run(t, c, "ROLLBACK")
		found := false
		for _, row := range r.Rows {
			found = found || Parse(row.String(0)) == want
		}
		if !found {
			t.Errorf("%s: want %s, got %v", sql, want, r.Rows)
		}
	}
}
