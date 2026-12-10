package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"

	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
	sessiontool "pretty-reasonix/internal/tool"
)

// Deps is what a controller is built from.
//
// A struct rather than six arguments: the list grows with the engine, and a caller that passes them
// positionally would one day pass a transcript where a sink was expected and find out at runtime.
type Deps struct {
	Provider   provider.Provider
	Transcript *session.Transcript
	Sink       event.Sink
	// Policy is the posture turns run under until it is changed. Each turn takes its own copy.
	Policy Policy
	Models []model.Model
	Tools  []string
	// Registry is the tools a call may name. Required for a turn that can do anything but talk, and checked
	// at boot so a missing one is an error rather than a turn that silently ignores every tool call.
	Registry *sessiontool.Registry
	// Boundary bounds every tool result on entry (E5-T3).
	Boundary sessiontool.Boundary
	// MaxSteps bounds the loop; zero means DefaultMaxSteps.
	MaxSteps int
	// Schemas are the tool definitions the model is shown. They arrive from the tool registry rather
	// than being derived from Tools, because a name is not a description and a schema is.
	Schemas []provider.ToolSchema
	// SystemPrompt replaces the built-in prompt. Empty takes the built-in, rendered for the
	// workspace root in the policy.
	SystemPrompt string
	// SwitchModel resolves a reference, checks the session's effort against the model it names, and
	// builds or reuses the provider for it. It is the one door through which the session changes
	// model, and the controller only opens it between turns.
	SwitchModel func(reference string) (Switched, error)
}

// Controller is the only thing a frontend calls.
//
// It holds the four things a turn needs — a provider, a transcript, a sink and the models this session
// may use — so that a frontend never assembles them for itself. That is the rule §6.2 states and this
// type is what makes it true: there is no other exported way in.
type Controller struct {
	systemPrompt string
	provider     provider.Provider
	transcript   *session.Transcript
	sink         event.Sink
	models       []model.Model
	tools        []string
	schemas      []provider.ToolSchema
	registry     *sessiontool.Registry
	boundary     sessiontool.Boundary
	maxSteps     int
	switchModel  func(reference string) (Switched, error)

	mu      sync.Mutex
	policy  Policy
	pending *Recovery
	current *turn
	// nextTurn is the number of the next turn, guarded by mu. A resumed session seeds it from the highest turn
	// already in its log, so ids never repeat across a resume.
	nextTurn uint64
	// saveReported is set once the session's first write failure has been announced, so a log that stopped writing
	// says so once rather than once per message for the rest of the session.
	saveReported atomic.Bool
}

// NewController wires a controller. Every field that a turn cannot run without is required: a
// controller without a sink has nowhere to report to.
func NewController(d Deps) (*Controller, error) {
	switch {
	case d.Provider == nil:
		return nil, errors.New("a controller needs a provider")
	case d.Transcript == nil:
		return nil, errors.New("a controller needs a transcript")
	case d.Sink == nil:
		return nil, errors.New("a controller needs a sink")
	}
	policy := d.Policy
	if policy.Preset == "" {
		policy.Preset = PresetBalanced
	}
	systemPrompt := d.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = BuiltInSystemPrompt(policy.Sandbox.WorkspaceRoot)
	}
	return &Controller{
		systemPrompt: systemPrompt,
		provider:     d.Provider,
		transcript:   d.Transcript,
		sink:         d.Sink,
		models:       d.Models,
		tools:        d.Tools,
		schemas:      d.Schemas,
		registry:     d.Registry,
		boundary:     d.Boundary,
		maxSteps:     maxStepsOr(d.MaxSteps),
		switchModel:  d.SwitchModel,
		policy:       policy,
		nextTurn:     nextTurnAfter(d.Transcript),
	}, nil
}

// SetPolicy changes the posture for turns that have not started yet.
//
// A turn in flight keeps the policy it began with: it was authorised under that posture, and letting a
// change reach backwards would mean the turn finished under terms nobody agreed to. This is the setter
// a frontend calls when a person switches preset, and it affects the next turn only.
func (c *Controller) SetPolicy(policy Policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if policy.Preset == "" {
		policy.Preset = PresetBalanced
	}
	c.policy = policy
}

// Policy is the posture the next turn will run under.
func (c *Controller) Policy() Policy {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.policy
}

// SwitchModel changes the model for turns that have not started yet.
//
// A switch is a change to the session, not a field on each turn: a running turn keeps the provider and
// model it began under, because its policy block, output cap and the request prefix are all frozen at
// its start. A model change discards the provider's cache, so it is a deliberate act, never something a
// turn does quietly. The reference is resolved here, not by the caller, so a caller cannot hand the
// session a model the configuration does not offer.
func (c *Controller) SwitchModel(reference string) (model.Model, error) {
	if c.switchModel == nil {
		return model.Model{}, errors.New("model switching is not available")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil {
		return model.Model{}, ErrSwitchWhileRunning
	}
	switched, err := c.switchModel(reference)
	if err != nil {
		return model.Model{}, err
	}
	if switched.Provider == nil {
		return model.Model{}, errors.New("model switching returned no provider")
	}
	// The effort moves with the model, because it was only ever checked against the old one: a level
	// one model offers can be one the next does not, and sending it anyway is the quiet mismatch the
	// effort rule exists to refuse.
	c.provider = switched.Provider
	c.policy.Model = switched.Model
	c.policy.Effort = switched.Effort
	c.models = []model.Model{switched.Model}
	return switched.Model, nil
}

// turn is one running turn: the handle a frontend holds and the channel it is told through.
type turn struct {
	id        string
	done      chan struct{}
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (t *turn) Done() <-chan struct{} { return t.done }

func (t *turn) Cancel() { t.cancel() }

func (t *turn) finish() { t.closeOnce.Do(func() { close(t.done) }) }

// Run starts a turn and returns a handle to it.
//
// The turn runs on its own goroutine and reports through the sink, because a frontend that blocked here
// could not render the turn it just started. The error is only for a turn that could not begin at all;
// anything later arrives as an event, since by then the caller is already reading.
// The interface return is the point: a frontend must be able to hold a handle without depending on the
// concrete turn type, which is the engine's business and will change.
//
//nolint:ireturn // TurnControl is the port E4-T2 exists to declare
func (c *Controller) Run(ctx context.Context, input TurnInput) (TurnControl, error) {
	if input.Text == "" {
		return nil, errors.New("a turn needs something to answer")
	}
	// Refused rather than defaulted: a nil context is a caller bug, and substituting Background here
	// would make the turn uncancellable in a way nothing would ever report. Checked before the lock is
	// taken, so refusing cannot leave it held.
	if ctx == nil {
		return nil, errors.New("a turn needs a context")
	}

	// A second turn while one is running is refused rather than queued: the transcript is append-only
	// and interleaving two writers into it would make the order of a conversation unanswerable.
	c.mu.Lock()
	if c.current != nil {
		c.mu.Unlock()
		return nil, errors.New("a turn is already running")
	}
	// Captured here, synchronously, and handed to the goroutine as a value. Anything SetPolicy does
	// from this moment on applies to the next turn, which is what makes a mid-turn change harmless
	// rather than a race.
	frozen := c.policy
	if input.Effort.IsSet() {
		frozen.Effort = input.Effort
	}
	turnCtx, cancel := context.WithCancel(ctx)
	id := fmt.Sprintf("turn-%04d", c.nextTurn)
	c.nextTurn++
	running := &turn{id: id, done: make(chan struct{}), cancel: cancel}
	c.current = running
	c.mu.Unlock()

	go c.run(turnCtx, running, input, frozen)
	return running, nil
}

// run is the turn itself. It records the host's blocks — the recovery record and the policy the turn
// was authorised under — then what was asked, so the request ends on the thing the model was asked to do.
func (c *Controller) run(ctx context.Context, running *turn, input TurnInput, policy Policy) {
	defer func() {
		c.mu.Lock()
		c.current = nil
		c.mu.Unlock()
		running.finish()
	}()

	c.sink.Emit(event.TurnStarted{TurnID: running.id, Input: input.Text})

	// Host-authored blocks come before the person's input, so the request the model reads ends on
	// the thing it was asked to do: models weight the end of the prompt heavily, and bookkeeping after
	// the ask buries it.
	if pending := c.takeRecovery(); pending != nil {
		c.record(session.Message{
			ID:           running.id + "/recovery",
			Role:         provider.RoleUser,
			Content:      pending.Render(),
			HostAuthored: true,
		})
		c.sink.Emit(event.Notice{Level: event.NoticeInfo, Code: "turn.recovered", Text: pending.TurnID})
	}
	c.record(session.Message{
		ID:           running.id + "/policy",
		Role:         provider.RoleUser,
		Content:      policy.Block(),
		HostAuthored: true,
	})
	c.record(session.Message{
		ID:   running.id + "/input",
		Role: provider.RoleUser,
		// RawContent is what arrived, Content is what the model should read. Until something rewrites
		// one into the other they are the same, and the record keeps both slots so that stays true
		// when it changes.
		Content:    input.Text,
		RawContent: input.Text,
	})

	// Checked before the request rather than after it: a cancelled turn must not spend a request, and
	// "cancelled" must not be reported as "failed" merely because a provider was reached and refused.
	if ctx.Err() != nil {
		c.recordRecovery(Recovery{TurnID: running.id, Input: input.Text, Cancelled: true})
		c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusCancelled})
		return
	}

	// The turn is a loop: a round, then whatever tools it asked for, then another round. One round would
	// answer the first question and ignore every tool call inside the answer, which is what this ticket
	// exists to fix — the tools and the executor both worked and nothing joined them.
	for roundNum := 1; roundNum <= c.maxSteps; roundNum++ {
		round, err := c.Round(ctx, running.id, policy, roundNum)
		if err != nil {
			c.endWithError(running, input, round, err)
			return
		}
		if len(round.Calls) == 0 {
			c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusDone, Usage: round.Usage})
			return
		}

		outcome := Executor{Registry: c.registry, Boundary: c.boundary, Sink: c.sink, TurnID: running.id}.Run(ctx, PlanBatch(round.Calls, c.registry))
		for _, message := range outcome.Messages(running.id, roundNum) {
			c.record(message)
		}
		switch {
		case outcome.Interrupted:
			c.recordRecovery(Recovery{TurnID: running.id, Input: input.Text, Cancelled: true})
			c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusCancelled})
			return
		case outcome.Cut:
			// A decision barrier ended the batch. Approvals are E7's, so the turn stops honestly rather
			// than reporting the held-back calls as refused.
			c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusBlocked})
			return
		}
	}
	// The budget ran out with the model still asking. Blocked rather than done, because the turn did not
	// finish and saying so is the difference between a resumable turn and a lost one.
	c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusBlocked})
}

// endWithError records what a failed round had managed and reports it.
func (c *Controller) endWithError(running *turn, input TurnInput, round Round, err error) {
	if errors.Is(err, context.Canceled) {
		// Stopped rather than broken, so the next turn resumes instead of starting over.
		c.recordRecovery(Recovery{TurnID: running.id, Input: input.Text, Cancelled: true, Progress: round.Progress()})
		c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusCancelled, Usage: round.Usage})
		return
	}
	c.recordRecovery(Recovery{TurnID: running.id, Input: input.Text, Err: err, Progress: round.Progress()})
	c.sink.Emit(event.Notice{Level: event.NoticeError, Code: "turn.failed", Text: err.Error()})
	c.sink.Emit(event.TurnDone{TurnID: running.id, Status: event.StatusFailed, Usage: round.Usage})
}

// DefaultMaxSteps is how many round trips a turn may take when nobody says.
//
// Finite because a model that keeps asking forever is a bug rather than a long task, and generous because one
// tool call per round is ordinary: read, edit, run, read the failure, edit again.
const DefaultMaxSteps = 12

// maxStepsOr turns "unset" into the default without letting zero mean infinity.
func maxStepsOr(steps int) int {
	if steps <= 0 {
		return DefaultMaxSteps
	}
	return steps
}

// recordRecovery keeps what the next turn should know, replacing any record still waiting: two interrupted
// turns in a row describe the most recent one, because that is where the work actually stopped.
func (c *Controller) recordRecovery(r Recovery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = &r
}

// takeRecovery hands over the pending record, if there is one, exactly once.
func (c *Controller) takeRecovery() *Recovery {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.pending
	c.pending = nil
	return pending
}

// Messages is the transcript in order, including entries a request never sees.
func (c *Controller) Messages() []session.Message { return c.transcript.All() }

// Models are the ones this session may use.
//
// Read under the lock, because a switch replaces it.
func (c *Controller) Models() []model.Model {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.models
}

// Tools are the tool names available to the model.
func (c *Controller) Tools() []string { return c.tools }

// Answer delivers a decision for a call an ApprovalRequested event named.
//
// Refused while no turn is running, so a card left on screen from a turn that ended cannot decide a
// later one — the difference between an approval and a blank cheque.
func (c *Controller) Answer(callID string, _ event.Decision) error {
	c.mu.Lock()
	running := c.current
	c.mu.Unlock()
	if running == nil {
		return fmt.Errorf("%w (call %q)", ErrNoTurn, callID)
	}
	return nil
}

// turnIDPattern finds the turn number in a message id. Other ids are left alone: a log may hold messages no turn wrote.
var turnIDPattern = regexp.MustCompile(`^turn-([0-9]+)/`)

// nextTurnAfter reads the highest turn id already in the transcript, so a resumed session continues
// where its log stopped rather than repeating ids it already wrote. A session with no turns starts at one.
func nextTurnAfter(transcript *session.Transcript) uint64 {
	var highest uint64
	for _, message := range transcript.All() {
		match := turnIDPattern.FindStringSubmatch(message.ID)
		if match == nil {
			continue
		}
		if n, err := strconv.ParseUint(match[1], 10, 64); err == nil && n > highest {
			highest = n
		}
	}
	return highest + 1
}

// record appends m to the transcript and, the first time the session fails to save, says so at once.
//
// Append keeps its failure rather than returning it, so that a disk problem cannot cost the answer the turn produced;
// but kept and unspoken, a failure at minute one was first heard of at exit, after an hour that was never written.
// Checking here, after every append, is what turns "reported at Close" into "reported when it happened".
func (c *Controller) record(m session.Message) {
	c.transcript.Append(m)
	err := c.transcript.WriteError()
	if err == nil || !c.saveReported.CompareAndSwap(false, true) {
		return
	}
	c.sink.Emit(event.Notice{
		Level: event.NoticeWarn,
		Code:  event.CodeSessionWriteFailed,
		Text:  "this session is no longer being saved: " + err.Error(),
	})
}
