package queue

// The warm-pause protocol (ADR-183) between a server replica and the runner
// that holds a paused run warm: a request on the run's own subject, answered
// by that runner alone. A server that hears no runner — none subscribed, a
// timeout, a refusal — resumes the run cold, exactly as before warm pauses.

// WarmCommandKind names what a warm command asks of the holding runner.
type WarmCommandKind string

const (
	// WarmAnswer hands the holder the human's answer: continue in place.
	WarmAnswer WarmCommandKind = "answer"
	// WarmPark asks the holder to park the run now: bank its scratch and
	// free its sandbox and slot, as a pause did before warm pauses.
	WarmPark WarmCommandKind = "park"
)

// WarmCommand is the body of a request on a run's warm subject.
type WarmCommand struct {
	Kind WarmCommandKind `json:"kind"`
	// Answer: what Engine.Resume takes, the receipt the resume surface
	// minted, and the run revision the answer was read at — the warm
	// continuation is refused by a run that moved since.
	Answers            map[string]any `json:"answers,omitempty"`
	HostInputs         map[string]any `json:"host_inputs,omitempty"`
	ReceiptID          string         `json:"receipt_id,omitempty"`
	ExpectedCASVersion int64          `json:"expected_cas_version,omitempty"`
	// Park: why ("evicted", "mutation", "cold_resume").
	Reason string `json:"reason,omitempty"`
}

// WarmOutcome is how the holder answered a warm command.
type WarmOutcome string

const (
	// WarmContinued: the answer is recorded and the run claimed; it
	// continues in place.
	WarmContinued WarmOutcome = "continued"
	// WarmParked: the run is parked (or parking); its runner lets it go.
	WarmParked WarmOutcome = "parked"
	// WarmRefused: the holder did not take the command — the run moved, it
	// is already continuing, the answer was refused before any write. The
	// caller resumes cold.
	WarmRefused WarmOutcome = "refused"
)

// WarmReply is the holder's answer to a warm command.
type WarmReply struct {
	Outcome WarmOutcome `json:"outcome"`
	Error   string      `json:"error,omitempty"`
}
