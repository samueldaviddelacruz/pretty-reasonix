package agent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
)

// TestSwitchModelBetweenTurns: the next turn runs against the switched-to provider, and the old one
// receives nothing more.
func TestSwitchModelBetweenTurns(t *testing.T) {
	t.Parallel()
	providerA := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first")}}
	providerB := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("second")}}
	models := map[string]model.Model{
		"a/m": {Provider: "a", Name: "m"},
		"b/m": {Provider: "b", Name: "m"},
	}
	providers := map[string]provider.Provider{"a": providerA, "b": providerB}
	resolver := func(reference string) (model.Model, provider.Provider, error) {
		m, ok := models[reference]
		if !ok {
			return model.Model{}, nil, errors.New("unknown reference " + reference)
		}
		return m, providers[m.Provider], nil
	}

	c, err := agent.NewController(agent.Deps{
		Provider:    providerA,
		Transcript:  &session.Transcript{},
		Sink:        &recorder{},
		Policy:      policyWith(agent.PresetBalanced),
		SwitchModel: resolver,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}

	control, err := c.Run(context.Background(), agent.TurnInput{Text: "first"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()

	resolved, err := c.SwitchModel("b/m")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if resolved.Name != "m" || resolved.Provider != "b" {
		t.Fatalf("switched to %+v, want b/m", resolved)
	}

	control, err = c.Run(context.Background(), agent.TurnInput{Text: "second"})
	if err != nil {
		t.Fatalf("Run after switch: %v", err)
	}
	<-control.Done()

	if got := len(providerA.seen()); got != 1 {
		t.Fatalf("provider A received %d requests, want 1: the switch must not reach backwards", got)
	}
	if got := len(providerB.seen()); got != 1 {
		t.Fatalf("provider B received %d requests, want 1", got)
	}

	// The switched model is what the next turn was authorised under, so its policy block names it.
	var secondBlock string
	for _, m := range c.Messages() {
		if m.HostAuthored && strings.HasSuffix(m.ID, "/policy") && strings.Contains(m.Content, "preset:") {
			secondBlock = m.Content
		}
	}
	if !strings.Contains(secondBlock, "model: m") {
		t.Fatalf("the next turn's policy block does not name the switched model:\n%s", secondBlock)
	}
	// And the session's model list tracks the switch, so a picker built from it is honest.
	if got := c.Models(); len(got) != 1 || got[0].Provider != "b" {
		t.Fatalf("Models() = %+v, want the switched model", got)
	}
}

// TestSwitchModelRefusedWhileTurnRunning: the running turn is unaffected and the switch is refused
// with the stable error.
func TestSwitchModelRefusedWhileTurnRunning(t *testing.T) {
	t.Parallel()
	blocking := &blockingProvider{entered: make(chan struct{})}
	resolver := func(string) (model.Model, provider.Provider, error) {
		return model.Model{Provider: "b", Name: "m"}, &scriptedProvider{answers: [][]provider.Chunk{textAnswer("second")}}, nil
	}

	c, err := agent.NewController(agent.Deps{
		Provider:    blocking,
		Transcript:  &session.Transcript{},
		Sink:        &recorder{},
		Policy:      policyWith(agent.PresetBalanced),
		SwitchModel: resolver,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}

	control, err := c.Run(context.Background(), agent.TurnInput{Text: "go"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-blocking.entered

	if _, err := c.SwitchModel("b/m"); !errors.Is(err, agent.ErrSwitchWhileRunning) {
		t.Fatalf("SwitchModel during a turn: %v, want ErrSwitchWhileRunning", err)
	}

	control.Cancel()
	<-control.Done()
}
