// Package builtin assembles the integrations that ship with the orchestrator.
package builtin

import (
	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/integrations/diyhost"
	"github.com/hutchx86/diy-orchestrator/integrations/diyinference"
	"github.com/hutchx86/diy-orchestrator/integrations/diykey"
	"github.com/hutchx86/diy-orchestrator/integrations/diyphone"
	"github.com/hutchx86/diy-orchestrator/integrations/diyport"
	"github.com/hutchx86/diy-orchestrator/integrations/diysdwan"
	"github.com/hutchx86/diy-orchestrator/integrations/diyswitch"
)

// Items returns the built-in integration set. Callers that add discovered
// integrations append to this and pass the result to integrations.New.
func Items() []integrations.Integration {
	return []integrations.Integration{
		diyhost.New(),
		diyport.New(),
		diykey.New(),
		diyswitch.New(),
		diysdwan.New(),
		diyphone.New(),
		diyinference.New(),
	}
}

// New returns the built-in integration registry.
func New() (*integrations.Registry, error) {
	return integrations.New(Items()...)
}

// MustNew is for callers whose built-in set is compile-time constant. It
// panics only if the static catalog itself is inconsistent.
func MustNew() *integrations.Registry {
	registry, err := New()
	if err != nil {
		panic("integrations: " + err.Error())
	}
	return registry
}
