package agent_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
)

var (
	modelA = model.Model{Provider: "a", Name: "model-a"}
	modelB = model.Model{Provider: "b", Name: "model-b"}
)

// switchTo is a switch that always lands on model B with the given effort and provider, or fails.
func switchTo(p provider.Provider, effort provider.Effort, err error) func(string) (agent.Switched, error) {
	return func(reference string) (agent.Switched, error) {
		if err != nil {
			return agent.Switched{}, err
		}
		if reference != "b/model-b" {
			return agent.Switched{}, errors.New("unknown reference " + reference)
		}
		return agent.Switched{Model: modelB, Effort: effort, Provider: p}, nil
	}
}

// switchController is a controller on model A at high effort, served by providerA.
func switchController(t *testing.T, providerA provider.Provider, switchModel func(string) (agent.Switched, error)) *agent.Controller {
	t.Helper()
	policy := policyWith(agent.PresetBalanced)
	policy.Model = modelA
	policy.Effort = provider.EffortHigh
	c, err := agent.NewController(agent.Deps{
		Provider:    providerA,
		Transcript:  &session.Transcript{},
		Sink:        &recorder{},
		Policy:      policy,
		Models:      []model.Model{modelA},
		SwitchModel: switchModel,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	return c
}

// runToEnd runs one turn to its end.
func runToEnd(t *testing.T, c *agent.Controller, text string) {
	t.Helper()
	control, err := c.Run(context.Background(), agent.TurnInput{Text: text})
	if err != nil {
		t.Fatalf("Run(%q): %v", text, err)
	}
	<-control.Done()
}

// policyBlock returns the policy block a turn recorded.
func policyBlock(t *testing.T, c *agent.Controller, turnID string) string {
	t.Helper()
	for _, m := range c.Messages() {
		if m.ID == turnID+"/policy" {
			return m.Content
		}
	}
	t.Fatalf("%s recorded no policy block", turnID)
	return ""
}

// TestSwitchModelBetweenTurns: the next turn runs against the switched-to provider, and the old one
// receives nothing more. The model, its effort and the session's model list all move together.
func TestSwitchModelBetweenTurns(t *testing.T) {
	t.Parallel()
	providerA := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first")}}
	providerB := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("second")}}
	c := switchController(t, providerA, switchTo(providerB, provider.EffortLow, nil))

	runToEnd(t, c, "first")
	resolved, err := c.SwitchModel("b/model-b")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if resolved != modelB {
		t.Fatalf("switched to %+v, want %+v", resolved, modelB)
	}
	runToEnd(t, c, "second")

	if got := len(providerA.seen()); got != 1 {
		t.Fatalf("provider A received %d requests, want 1: the switch must not reach backwards", got)
	}
	seenB := providerB.seen()
	if len(seenB) != 1 {
		t.Fatalf("provider B received %d requests, want 1", len(seenB))
	}
	// The effort the switch resolved for B, not the one A was running at: A's level was only ever
	// checked against A.
	if seenB[0].Effort != provider.EffortLow {
		t.Errorf("B was asked for effort %q, want %q, the level resolved for B", seenB[0].Effort, provider.EffortLow)
	}
	block := policyBlock(t, c, "turn-0002")
	if !strings.Contains(block, "model: model-b") || !strings.Contains(block, "effort: low") {
		t.Errorf("the next turn's policy block does not describe the switched model:\n%s", block)
	}
	if got := c.Models(); len(got) != 1 || got[0] != modelB {
		t.Errorf("Models() = %+v, want the switched model", got)
	}
}

// gatedProvider answers only when the test lets it, so a turn can be held open mid-request.
type gatedProvider struct {
	*scriptedProvider
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (g *gatedProvider) Stream(ctx context.Context, request provider.Request) (<-chan provider.Chunk, error) {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.gate:
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // the turn's own cancellation, passed back as it came
	}
	return g.scriptedProvider.Stream(ctx, request)
}

// TestSwitchModelRefusedWhileTurnRunning: the switch is refused with the stable error, the running
// turn finishes on the model it began under, and the refused switch is not applied afterwards either.
func TestSwitchModelRefusedWhileTurnRunning(t *testing.T) {
	t.Parallel()
	providerA := &gatedProvider{
		scriptedProvider: &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first"), textAnswer("again")}},
		entered:          make(chan struct{}),
		gate:             make(chan struct{}),
	}
	providerB := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("never")}}
	c := switchController(t, providerA, switchTo(providerB, provider.EffortLow, nil))

	control, err := c.Run(context.Background(), agent.TurnInput{Text: "first"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-providerA.entered

	if _, err := c.SwitchModel("b/model-b"); !errors.Is(err, agent.ErrSwitchWhileRunning) {
		t.Fatalf("SwitchModel during a turn: %v, want ErrSwitchWhileRunning", err)
	}
	close(providerA.gate)
	<-control.Done()

	if block := policyBlock(t, c, "turn-0001"); !strings.Contains(block, "model: model-a") {
		t.Errorf("the running turn's policy block changed:\n%s", block)
	}
	if got := c.Policy().Model; got != modelA {
		t.Errorf("after a refused switch the session is on %+v, want %+v", got, modelA)
	}

	runToEnd(t, c, "again")
	if got := len(providerA.seen()); got != 2 {
		t.Errorf("provider A received %d requests, want 2: both turns belong to it", got)
	}
	if got := len(providerB.seen()); got != 0 {
		t.Errorf("provider B received %d requests from a switch that was refused", got)
	}
}

// TestAFailedSwitchChangesNothing: a reference that does not resolve, or a model that cannot take the
// effort asked for, is reported, and the session stays exactly where it was.
func TestAFailedSwitchChangesNothing(t *testing.T) {
	t.Parallel()
	refused := errors.New("the model offers no effort setting")
	providerA := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("still a")}}
	providerB := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("never")}}
	c := switchController(t, providerA, switchTo(providerB, provider.EffortUnset, refused))

	if _, err := c.SwitchModel("b/model-b"); !errors.Is(err, refused) {
		t.Fatalf("SwitchModel: %v, want the switch's own error", err)
	}
	if got := c.Policy(); got.Model != modelA || got.Effort != provider.EffortHigh {
		t.Errorf("a failed switch moved the session to %+v at %q", got.Model, got.Effort)
	}
	if got := c.Models(); len(got) != 1 || got[0] != modelA {
		t.Errorf("a failed switch changed Models() to %+v", got)
	}
	runToEnd(t, c, "next")
	if len(providerA.seen()) != 1 || len(providerB.seen()) != 0 {
		t.Errorf("after a failed switch A saw %d requests and B %d, want 1 and 0", len(providerA.seen()), len(providerB.seen()))
	}
}

// TestModelsIsSafeDuringASwitch: a frontend reads the model list from its own goroutine while a
// switch replaces it. Meaningful under -race, which is how the suite runs.
func TestModelsIsSafeDuringASwitch(t *testing.T) {
	t.Parallel()
	providerB := &scriptedProvider{}
	c := switchController(t, &scriptedProvider{}, switchTo(providerB, provider.EffortLow, nil))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			_ = c.Models()
		}
	}()
	for range 100 {
		if _, err := c.SwitchModel("b/model-b"); err != nil {
			t.Errorf("SwitchModel: %v", err)
			break
		}
	}
	<-done
}
