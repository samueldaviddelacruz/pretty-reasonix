// White-box: the switcher is unexported, and it is the decision these tests are about.
//
//nolint:testpackage // the subject is unexported
package assembly

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
)

// namedProvider is a provider that is never asked for anything: the switcher only hands it over.
type namedProvider struct{ name string }

func (p *namedProvider) Name() string { return p.name }

func (*namedProvider) Stream(context.Context, provider.Request) (<-chan provider.Chunk, error) {
	return nil, errors.New("not used")
}

// twoModels is one provider offering model-a, which takes high effort by default, model-b, which
// has no effort setting, and model-c, which defaults to low.
func twoModels() *config.Config {
	return &config.Config{
		DefaultModel: "p/model-a",
		Providers: []config.Provider{{
			Name:    "p",
			Kind:    "openai",
			BaseURL: "http://127.0.0.1:1/",
			Models:  []string{"model-a", "model-b", "model-c"},
			ModelOverrides: map[string]config.ModelOverride{
				"model-a": {SupportedEfforts: []string{"low", "high"}, DefaultEffort: "high"},
				"model-c": {SupportedEfforts: []string{"low", "high"}, DefaultEffort: "low"},
			},
		}},
	}
}

// countingBuild builds a fresh named provider per call and counts the calls.
func countingBuild(calls *int) func(model.Model) (provider.Provider, error) {
	return func(m model.Model) (provider.Provider, error) {
		*calls++
		return &namedProvider{name: m.Name}, nil
	}
}

func newTestSwitcher(t *testing.T, effortFlag string, calls *int) (*switcher, provider.Provider) {
	t.Helper()
	cfg := twoModels()
	first, err := model.Resolve(cfg, "p/model-a")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	firstProvider := &namedProvider{name: "first"}
	return newSwitcher(cfg, effortFlag, first, firstProvider, countingBuild(calls)), firstProvider
}

// TestASwitchResolvesTheReferenceAndReusesProviders: the reference names the model, a model's
// provider is built once, and switching back to the first model reuses the provider the run began with.
func TestASwitchResolvesTheReferenceAndReusesProviders(t *testing.T) {
	t.Parallel()
	calls := 0
	s, first := newTestSwitcher(t, "", &calls)

	toB, err := s.Switch("p/model-b")
	if err != nil {
		t.Fatalf("Switch to B: %v", err)
	}
	if toB.Model.Provider != "p" || toB.Model.Name != "model-b" {
		t.Errorf("switched to %+v, want p/model-b", toB.Model)
	}
	again, err := s.Switch("model-b")
	if err != nil {
		t.Fatalf("Switch to B by bare id: %v", err)
	}
	if again.Provider != toB.Provider {
		t.Error("switching to B a second time built a new provider instead of reusing the first")
	}
	back, err := s.Switch("p/model-a")
	if err != nil {
		t.Fatalf("Switch back to A: %v", err)
	}
	if back.Provider != first {
		t.Error("switching back to the first model did not reuse the provider the run began with")
	}
	if calls != 1 {
		t.Errorf("built %d providers, want 1: only B was new", calls)
	}
}

// TestASwitchResolvesEffortForTheNewModel: effort is resolved against the model being switched to,
// with the same rules as the start of a run.
func TestASwitchResolvesEffortForTheNewModel(t *testing.T) {
	t.Parallel()

	t.Run("with nothing asked for, the new model's own default applies", func(t *testing.T) {
		t.Parallel()
		calls := 0
		s, _ := newTestSwitcher(t, "", &calls)
		toB, err := s.Switch("p/model-b")
		if err != nil {
			t.Fatalf("Switch to B: %v", err)
		}
		if toB.Effort.IsSet() {
			t.Errorf("B has no effort setting and was given %q: A's default followed it", toB.Effort)
		}
		toC, err := s.Switch("p/model-c")
		if err != nil {
			t.Fatalf("Switch to C: %v", err)
		}
		if toC.Effort != provider.EffortLow {
			t.Errorf("C was given %q, want its own default %q", toC.Effort, provider.EffortLow)
		}
	})

	t.Run("a level asked for that the new model lacks refuses the switch", func(t *testing.T) {
		t.Parallel()
		calls := 0
		s, _ := newTestSwitcher(t, "high", &calls)
		if _, err := s.Switch("p/model-b"); !errors.Is(err, model.ErrUnsupportedEffort) {
			t.Fatalf("Switch to B with --effort high: %v, want ErrUnsupportedEffort", err)
		}
		if calls != 0 {
			t.Errorf("a refused switch built %d providers, want 0", calls)
		}
		toC, err := s.Switch("p/model-c")
		if err != nil {
			t.Fatalf("Switch to C with --effort high: %v", err)
		}
		if toC.Effort != provider.EffortHigh {
			t.Errorf("C was given %q, want the level asked for, %q", toC.Effort, provider.EffortHigh)
		}
	})
}

// TestAnUnknownReferenceBuildsNothing: a reference that does not resolve (here, a provider nobody
// configured) is the resolver's error, and no provider is built for it.
func TestAnUnknownReferenceBuildsNothing(t *testing.T) {
	t.Parallel()
	calls := 0
	s, _ := newTestSwitcher(t, "", &calls)
	if _, err := s.Switch("nobody/model-x"); err == nil {
		t.Fatal("switching to a model nobody configured succeeded")
	}
	if calls != 0 {
		t.Errorf("an unknown reference built %d providers", calls)
	}
}

// TestAProviderThatCannotBeBuiltIsReported: a failed build is the switch's error, and it is not
// cached, so the next attempt (after, say, the key was added) builds again.
func TestAProviderThatCannotBeBuiltIsReported(t *testing.T) {
	t.Parallel()
	cfg := twoModels()
	first, err := model.Resolve(cfg, "p/model-a")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	noKey := errors.New("no key")
	attempts := 0
	s := newSwitcher(cfg, "", first, &namedProvider{name: "first"}, func(model.Model) (provider.Provider, error) {
		attempts++
		return nil, noKey
	})
	for range 2 {
		if _, err := s.Switch("p/model-b"); !errors.Is(err, noKey) {
			t.Fatalf("Switch: %v, want the build's error", err)
		}
	}
	if attempts != 2 {
		t.Errorf("built %d times for two attempts, want 2: a failure must not be cached", attempts)
	}
}

// TestTheBuiltControllerCanSwitch: the switch Build hands the controller is the real one. A switcher
// that is correct and never wired in would pass every test above.
func TestTheBuiltControllerCanSwitch(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.HomeEnvVar, home)
	cfg := `default_model = "p/model-a"

[[providers]]
name = "p"
kind = "openai"
base_url = "http://127.0.0.1:1/"
models = ["model-a", "model-b"]
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	built, err := Build(Options{
		Root: t.TempDir(),
		Sink: event.NewChannelSink(),
		Now:  time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = built.Close() })

	switched, err := built.Controller.SwitchModel("p/model-b")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if switched.Name != "model-b" || built.Controller.Policy().Model.Name != "model-b" {
		t.Errorf("switched to %q and the policy names %q, want model-b for both",
			switched.Name, built.Controller.Policy().Model.Name)
	}
}
