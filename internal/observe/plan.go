// Package observe runs a migration in a throwaway database and watches what it
// does: which locks it takes, who has to wait for them, what it reads and
// rewrites, and how long it takes.
//
// There are three kinds of runs, because one cannot answer everything. Inspect
// stops after each statement and looks around, which is exact but disturbs the
// timing. Time runs the migration alone. Load runs it next to an application.
package observe

import (
	"context"
	"fmt"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// Step is one statement of a plan.
type Step struct {
	SQL  string
	Line int     // in the file, or 0
	Data *string // for COPY FROM STDIN
}

// Plan is what to run, in order.
type Plan struct {
	Steps []Step
	// OneTransaction puts all steps into a transaction. Otherwise each is on its
	// own, except between a BEGIN and a COMMIT among the steps.
	OneTransaction bool
}

// NewPlan makes a plan of a migration file.
func NewPlan(statements []sqltext.Statement, oneTransaction bool) Plan {
	p := Plan{OneTransaction: oneTransaction}
	for _, s := range statements {
		p.Steps = append(p.Steps, Step{SQL: s.Text, Line: s.Line, Data: s.Data})
	}
	return p
}

// PlanUp is the plan of a migration.
func PlanUp(m *source.Migration) Plan { return NewPlan(m.Up, m.OneTransaction) }

// PlanDown is the plan of its way back.
func PlanDown(m *source.Migration) Plan { return NewPlan(m.Down, m.DownOneTransaction) }

func (s Step) control() sqltext.Transaction { return sqltext.TransactionControl(s.SQL) }

func (s Step) run(ctx context.Context, c *pgwire.Conn) (*pgwire.Result, error) {
	if s.Data != nil {
		return c.CopyFrom(ctx, s.SQL, strings.NewReader(*s.Data))
	}
	results, err := c.Exec(ctx, s.SQL)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return &pgwire.Result{}, nil
	}
	return results[len(results)-1], nil
}

// StepError says which step failed.
type StepError struct {
	Step int
	Err  error
}

func (e *StepError) Error() string { return fmt.Sprintf("statement %d: %v", e.Step+1, e.Err) }
func (e *StepError) Unwrap() error { return e.Err }

// Apply runs a plan and nothing else.
func Apply(ctx context.Context, c *pgwire.Conn, p Plan) error {
	return p.each(ctx, c, func(i int) error {
		_, err := p.Steps[i].run(ctx, c)
		return err
	})
}

// each calls run for every step, inside the transaction that the plan wants. If
// a step fails, the open transaction is rolled back.
func (p Plan) each(ctx context.Context, c *pgwire.Conn, run func(i int) error) error {
	if p.OneTransaction {
		if _, err := c.Exec(ctx, "BEGIN"); err != nil {
			return err
		}
	}
	for i := range p.Steps {
		if err := run(i); err != nil {
			rollback(c)
			return &StepError{i, err}
		}
	}
	if p.OneTransaction || c.InTransaction() {
		// A deferred constraint can still fail here.
		if _, err := c.Exec(ctx, "COMMIT"); err != nil {
			rollback(c)
			return &StepError{len(p.Steps) - 1, err}
		}
	}
	return nil
}

func rollback(c *pgwire.Conn) {
	if c.InTransaction() {
		c.Exec(context.Background(), "ROLLBACK")
	}
}
