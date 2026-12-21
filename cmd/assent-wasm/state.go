//go:build js && wasm

package main

import (
	"context"
	"time"

	"github.com/zkrebbekx/chronicle"

	"github.com/zkrebbekx/assent"
)

// chronicleLog builds a fresh append-only audit log over an in-memory store —
// the compliance boundary assent writes every event to. Mirrors the README's
// chronicle.NewLog(chronicle.NewMemStore()).
func chronicleLog() *chronicle.Log {
	return chronicle.NewLog(chronicle.NewMemStore())
}

// --- state DTOs the page renders from ---------------------------------------

type decisionDTO struct {
	Actor     actorDTO  `json:"actor"`
	Authority *actorDTO `json:"authority,omitempty"`
	Group     string    `json:"group,omitempty"`
	Approve   bool      `json:"approve"`
	Reason    string    `json:"reason,omitempty"`
	At        string    `json:"at"`
}

type escStateDTO struct {
	BudgetHours float64       `json:"budgetHours"`
	Levels      []levelDTO    `json:"levels"`
	Action      string        `json:"action"`
	Fallback    assignmentDTO `json:"fallback"`
	Started     bool          `json:"started"`
	Fired       []string      `json:"fired"`
	Breached    bool          `json:"breached"`
}

type stepStateDTO struct {
	Index        int             `json:"index"`
	Name         string          `json:"name,omitempty"`
	Rule         ruleDTO         `json:"rule"`
	Approvers    []assignmentDTO `json:"approvers"`
	Escalation   *escStateDTO    `json:"escalation,omitempty"`
	Decisions    []decisionDTO   `json:"decisions"`
	ApprovedBy   []string        `json:"approvedBy"`
	QuorumNeeded int             `json:"quorumNeeded"`
	QuorumHave   int             `json:"quorumHave"`
	Status       string          `json:"status"`
}

type delegationViewDTO struct {
	From   actorDTO `json:"from"`
	To     actorDTO `json:"to"`
	Series []string `json:"series"`
	Start  string   `json:"start"`
	End    string   `json:"end"`
}

type trailDTO struct {
	Seq       int               `json:"seq"`
	Type      string            `json:"type"`
	Step      int               `json:"step"`
	Actor     actorDTO          `json:"actor"`
	Authority *actorDTO         `json:"authority,omitempty"`
	Approve   *bool             `json:"approve,omitempty"`
	Group     string            `json:"group,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	At        string            `json:"at"`
	Extra     map[string]string `json:"extra,omitempty"`
}

type stateDTO struct {
	SessionID   string              `json:"sessionId"`
	ReqID       string              `json:"reqId"`
	State       string              `json:"state"`
	Maker       actorDTO            `json:"maker"`
	Series      string              `json:"series,omitempty"`
	Subject     string              `json:"subject,omitempty"`
	StepIndex   int                 `json:"stepIndex"`
	Clock       string              `json:"clock"`
	SoD         string              `json:"sod"`
	Steps       []stepStateDTO      `json:"steps"`
	Delegations []delegationViewDTO `json:"delegations"`
	Trail       []trailDTO          `json:"trail"`
	Error       string              `json:"error,omitempty"`
	Code        string              `json:"code,omitempty"`
}

// stateOf reads the live engine's snapshot and audit trail and assembles the one
// value the page renders from. The static configuration — each step's approvers,
// rule and escalation spec — comes from the snapshot; everything dynamic — the
// decisions, the distinct approving authorities, the warn and breach firings,
// and the per-step status — is reconstructed from the append-only trail, so the
// bridge reads only assent's exported surface (Snapshot and Trail).
//
// opErr is the outcome of the operation that produced this render. A nil opErr
// is a clean call. A non-nil opErr is an expected engine rejection, embedded as
// {error, code} beside the unchanged state so the page can show it.
func (b *bridge) stateOf(ctx context.Context, s *session, opErr error) (any, error) {
	snap, err := s.eng.Snapshot(ctx, s.reqID)
	if err != nil {
		return nil, err
	}
	trail, err := s.eng.Trail(ctx, s.reqID)
	if err != nil {
		return nil, err
	}
	rp := replayTrail(trail, len(snap.Chain))
	steps := make([]stepStateDTO, 0, len(snap.Chain))
	for i := range snap.Chain {
		steps = append(steps, rp.stepView(i, &snap))
	}
	out := stateDTO{
		SessionID:   s.id,
		ReqID:       s.reqID,
		State:       string(snap.State),
		Maker:       actorView(snap.Maker),
		Series:      snap.Series,
		Subject:     snap.Subject,
		StepIndex:   snap.StepIndex,
		Clock:       s.clock.Format(time.RFC3339),
		SoD:         s.sod,
		Steps:       steps,
		Delegations: delegationViews(s.grants),
		Trail:       trailViews(trail),
	}
	if opErr != nil {
		out.Error = opErr.Error()
		out.Code = errCode(opErr)
	}
	return out, nil
}

// stepDyn is the dynamic state of one step, rebuilt from the trail.
type stepDyn struct {
	decisions  []decisionDTO
	approvedBy []string
	approvedID map[string]bool
	warned     []string
	breached   bool
}

// replay is the result of one pass over the trail: the dynamic state of each
// step, the steps that advanced, and where an approval or rejection landed (-1
// for none).
type replay struct {
	dyn          []stepDyn
	advancedFrom map[int]bool
	approvedAt   int
	rejectedAt   int
}

// replayTrail makes one pass over the trail to rebuild the dynamic state of
// each of n steps.
func replayTrail(trail []assent.AuditEntry, n int) *replay {
	rp := &replay{dyn: make([]stepDyn, n), advancedFrom: map[int]bool{}, approvedAt: -1, rejectedAt: -1}
	for i := range rp.dyn {
		rp.dyn[i].approvedID = map[string]bool{}
	}
	for i := range trail {
		en := &trail[i]
		if en.Step < 0 || en.Step >= n {
			continue
		}
		d := &rp.dyn[en.Step]
		switch en.Type {
		case assent.EventDecision:
			d.addDecision(en)
		case assent.EventAdvanced:
			rp.advancedFrom[en.Step] = true
		case assent.EventApproved:
			rp.approvedAt = en.Step
		case assent.EventRejected:
			rp.rejectedAt = en.Step
		case assent.EventWarned:
			if en.Extra != nil {
				d.warned = append(d.warned, en.Extra["level"])
			}
		case assent.EventEscalated, assent.EventAutoApproved:
			d.breached = true
		}
	}
	return rp
}

// addDecision records a decision event, and counts its authority once as an
// approver when it approves.
func (d *stepDyn) addDecision(en *assent.AuditEntry) {
	dec := decisionDTO{
		Actor:  actorView(en.Actor),
		Group:  en.Group,
		Reason: en.Reason,
		At:     en.At.Format(time.RFC3339),
	}
	if en.Approve != nil {
		dec.Approve = *en.Approve
	}
	authID := en.Actor.ID
	if en.Authority != nil {
		a := actorView(*en.Authority)
		dec.Authority = &a
		authID = en.Authority.ID
	}
	d.decisions = append(d.decisions, dec)
	if dec.Approve && !d.approvedID[authID] {
		d.approvedID[authID] = true
		d.approvedBy = append(d.approvedBy, authID)
	}
}

// stepView joins step i's configuration from the snapshot with its replayed
// dynamic state.
func (rp *replay) stepView(i int, snap *assent.RequestSnapshot) stepStateDTO {
	cs := &snap.Chain[i]
	dyn := &rp.dyn[i]
	approvers := make([]assignmentDTO, 0, len(cs.Approvers))
	for _, a := range cs.Approvers {
		approvers = append(approvers, assignmentDTO{User: a.User, Group: a.Group})
	}
	sd := stepStateDTO{
		Index:        i,
		Name:         cs.Name,
		Rule:         ruleDTO{Kind: cs.Rule.Kind.String(), N: cs.Rule.N},
		Approvers:    approvers,
		Decisions:    dyn.decisions,
		ApprovedBy:   dyn.approvedBy,
		QuorumNeeded: quorumNeeded(cs),
		QuorumHave:   len(dyn.approvedBy),
	}
	if sd.Decisions == nil {
		sd.Decisions = []decisionDTO{}
	}
	if sd.ApprovedBy == nil {
		sd.ApprovedBy = []string{}
	}
	if cs.Escalation != nil {
		sd.Escalation = escView(cs.Escalation, dyn, i <= snap.StepIndex)
	}
	sd.Status = stepStatus(i, snap, rp.advancedFrom, rp.approvedAt, rp.rejectedAt)
	return sd
}

// quorumNeeded is how many distinct approvals complete the step.
func quorumNeeded(cs *assent.StepState) int {
	switch cs.Rule.Kind {
	case assent.KindAnyone:
		return 1
	case assent.KindQuorum:
		return cs.Rule.N
	case assent.KindUnanimous:
		return len(cs.Approvers)
	}
	return 0
}

// escView renders a step's escalation spec with its replayed warn and breach
// firings. started reports whether the step's SLA clock has started.
func escView(esc *assent.Escalation, dyn *stepDyn, started bool) *escStateDTO {
	levels := make([]levelDTO, 0, len(esc.Levels))
	for _, l := range esc.Levels {
		levels = append(levels, levelDTO{Name: l.Name, AtHours: l.At.Hours()})
	}
	warned := dyn.warned
	if warned == nil {
		warned = []string{}
	}
	return &escStateDTO{
		BudgetHours: esc.Budget.Hours(),
		Levels:      levels,
		Action:      esc.Action.String(),
		Fallback:    assignmentDTO{User: esc.Fallback.User, Group: esc.Fallback.Group},
		Started:     started,
		Fired:       warned,
		Breached:    dyn.breached,
	}
}

// actorView renders an actor.
func actorView(a assent.Actor) actorDTO { return actorDTO{ID: a.ID, Name: a.Name} }

// delegationViews renders the session's grants.
func delegationViews(grants []assent.Delegation) []delegationViewDTO {
	dels := make([]delegationViewDTO, 0, len(grants))
	for i := range grants {
		g := &grants[i]
		dels = append(dels, delegationViewDTO{
			From:   actorView(g.From),
			To:     actorView(g.To),
			Series: g.Series,
			Start:  g.Window.Start.Format(time.RFC3339),
			End:    g.Window.End.Format(time.RFC3339),
		})
	}
	return dels
}

// trailViews renders the audit trail.
func trailViews(trail []assent.AuditEntry) []trailDTO {
	tr := make([]trailDTO, 0, len(trail))
	for i := range trail {
		en := &trail[i]
		t := trailDTO{
			Seq:    en.Seq,
			Type:   en.Type,
			Step:   en.Step,
			Actor:  actorView(en.Actor),
			Group:  en.Group,
			Reason: en.Reason,
			At:     en.At.Format(time.RFC3339),
			Extra:  en.Extra,
		}
		if en.Authority != nil {
			a := actorView(*en.Authority)
			t.Authority = &a
		}
		if en.Approve != nil {
			b := *en.Approve
			t.Approve = &b
		}
		tr = append(tr, t)
	}
	return tr
}

// stepStatus classifies a step for the chain visualization: a step that
// completed and advanced or approved is "complete"; the step a rejection landed
// on is "rejected"; the current step of a pending request is "active"; a step
// past the active index is "complete"; anything else is "pending".
func stepStatus(i int, snap *assent.RequestSnapshot, advancedFrom map[int]bool, approvedAt, rejectedAt int) string {
	if rejectedAt == i {
		return "rejected"
	}
	if advancedFrom[i] || approvedAt == i {
		return "complete"
	}
	if i < snap.StepIndex {
		return "complete"
	}
	if snap.State == assent.Pending && i == snap.StepIndex {
		return "active"
	}
	return "pending"
}
