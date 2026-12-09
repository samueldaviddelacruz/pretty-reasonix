package assembly

import (
	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
)

// switcher is the session's one way to change model: it resolves a reference, checks the effort
// against the model it names, and builds or reuses that model's provider.
//
// Its own type, not a closure inside Build, so the decision can be tested without a terminal, a
// home directory or a network. The controller calls it only between turns and under its lock, so
// the cache needs no lock of its own.
type switcher struct {
	cfg *config.Config
	// effortFlag is what --effort asked for, kept so a switch applies the same request to the new
	// model that Build applied to the first: a level asked for is checked again, and with none asked
	// for the new model's own default applies, not the old one's.
	effortFlag string
	build      func(model.Model) (provider.Provider, error)
	// built is keyed by provider and model. Rebuilding on every switch would throw away the
	// connection and the vendor's prefix cache, and switching back is the common case.
	built map[string]provider.Provider
}

func newSwitcher(
	cfg *config.Config,
	effortFlag string,
	first model.Model,
	firstProvider provider.Provider,
	build func(model.Model) (provider.Provider, error),
) *switcher {
	return &switcher{
		cfg:        cfg,
		effortFlag: effortFlag,
		build:      build,
		built:      map[string]provider.Provider{providerKey(first): firstProvider},
	}
}

// Switch resolves reference (E3-T10's rules) and returns what the session should run under next.
//
// Effort is resolved before any provider is built, so a model that cannot honour the level asked
// for is refused without opening a connection for it.
func (s *switcher) Switch(reference string) (agent.Switched, error) {
	resolved, err := model.Resolve(s.cfg, reference)
	if err != nil {
		return agent.Switched{}, err
	}
	effort, err := resolveEffort(s.cfg, resolved, s.effortFlag)
	if err != nil {
		return agent.Switched{}, err
	}
	key := providerKey(resolved)
	built, ok := s.built[key]
	if !ok {
		built, err = s.build(resolved)
		if err != nil {
			return agent.Switched{}, err
		}
		s.built[key] = built
	}
	return agent.Switched{Model: resolved, Effort: effort, Provider: built}, nil
}

func providerKey(m model.Model) string { return m.Provider + "/" + m.Name }
