// Package diyinference owns the shared inference service integration.
package diyinference

import (
	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/internal/control"
)

// Integration implements integrations.Integration.
type Integration struct{}

// New returns the diy-inference integration.
func New() integrations.Integration { return Integration{} }

func (Integration) Metadata() integrations.Metadata {
	return integrations.Metadata{
		Kind: "diy-inference", Category: "ai", Path: "diy-inference", Name: "diy-inference",
		Mark: "IN", Class: "k-inference",
		Summary:      "Shared detector and model-conversion service for the device projects.",
		Requirements: "A Python 3.11 host or the standalone Docker stack. No Protect console is needed.",
		Order:        55,
		GroupOrder:   55,
	}
}

func (Integration) Install() integrations.Install {
	return integrations.Install{Console: integrations.ConsoleIgnored}
}

func (Integration) GroupSummary(group string) string {
	return integrations.DefaultGroupSummary(group)
}

func (Integration) PrimaryMetric() string { return "inference.requests" }

func (Integration) NavNodes() []string { return []string{"deployments"} }

func (Integration) Actions() []control.Action {
	return []control.Action{
		{
			Name:         "inference.restart",
			Group:        "Service",
			Label:        "Restart inference",
			Description:  "Restart the diy-inference process. The service manager or Compose starts it again.",
			Interruptive: true,
		},
		{
			Name:        "inference.reboot",
			Group:       "Service",
			Label:       "Reboot inference host",
			Description: "Reboot the Linux host running diy-inference. Requires the confirm field.",
			Destructive: true,
			Fields: []control.Field{
				{Name: "confirm", Label: "Type reboot", Type: "text", Required: true,
					Help: "Must be exactly reboot."},
			},
		},
		{
			Name:        "settings.get",
			Group:       "Settings",
			Label:       "Read model settings",
			Description: "Return the shared model selections and current values for this deployment.",
		},
		{
			Name:        "settings.set",
			Group:       "Settings",
			Label:       "Apply model settings",
			Description: "Validate and save the shared detector, face and LPR model selections.",
			Fields: []control.Field{
				{Name: "values", Label: "Settings JSON", Type: "secret", Required: true,
					Help: "JSON object of model setting to value."},
				{Name: "restart", Label: "Restart after saving", Type: "bool",
					Help: "Restart the service so the new models take effect."},
			},
		},
		{
			Name:        "settings.restart",
			Group:       "Settings",
			Label:       "Restart inference",
			Description: "Restart the service so saved model settings take effect.",
		},
	}
}
