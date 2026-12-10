package api

import (
	"riply/internal/config"
	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/rip"
)

// keyOrdersSetter is what the registry needs from the naming chain: the
// two push-style mutators. *naming.Chain satisfies it; tests use a fake.
type keyOrdersSetter interface {
	SetAPIKey(name, key string)
	SetOrders(movies, tv []string)
}

// liveSettings is the consumer-owned registry for settings that must reach
// running consumers without a restart. config.Store reports WHAT changed
// (config.Propagations, ADR-0004); this module owns HOW each change reaches
// the consumer, so a new live setting is registered here once instead of
// being re-derived in the PUT handler. Decision-time readers (ripcycle)
// don't register: they read the store's snapshot at every decision.
type liveSettings struct {
	cfg   func() config.Config
	namer keyOrdersSetter
	// ripper returns the current ripper (tests replace it on the Server);
	// the MinLengthSetter assertion happens per push, not at construction.
	ripper func() rip.Ripper
}

// newLiveSettings builds the registry and seeds the current values onto
// the consumers once — the one place construction-time seeding lives
// (previously duplicated in main for both the initial ripper and the
// fresh-install ripper).
func newLiveSettings(cfg func() config.Config, namer keyOrdersSetter, ripper func() rip.Ripper) *liveSettings {
	// A nil *naming.Chain passed as the interface is non-nil; normalize it
	// so the nil guards below actually guard.
	if chain, ok := namer.(*naming.Chain); ok && chain == nil {
		namer = nil
	}
	l := &liveSettings{cfg: cfg, namer: namer, ripper: ripper}
	l.seed()
	return l
}

// seed pushes the store's current values onto every push-style consumer.
func (l *liveSettings) seed() {
	l.applyMinTitleLength()
	if l.namer != nil {
		m := l.cfg().Metadata
		l.namer.SetOrders(m.Movies, m.TV)
	}
}

// Changed applies one Apply round's propagations: only what the store
// reported as changed, read from the store's current snapshot.
func (l *liveSettings) Changed(props config.Propagations) {
	if props.MinTitleLengthChanged {
		l.applyMinTitleLength()
	}
	if l.namer == nil {
		return
	}
	if len(props.ProviderKeysChanged) > 0 {
		c := l.cfg()
		for _, name := range props.ProviderKeysChanged {
			l.namer.SetAPIKey(name, c.ProviderKey(name))
		}
	}
	if props.OrdersChanged {
		m := l.cfg().Metadata
		l.namer.SetOrders(m.Movies, m.TV)
		logger.Info("Metadata provider orders updated")
	}
}

func (l *liveSettings) applyMinTitleLength() {
	if setter, ok := l.ripper().(rip.MinLengthSetter); ok {
		setter.SetMinTitleLength(l.cfg().MinTitleLength)
	}
}
