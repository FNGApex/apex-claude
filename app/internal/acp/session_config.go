package acp

import (
	"cmp"
	"fmt"
	"strings"
)

// CheckModelAndEffort returns an error naming the model and effort a session runs on, unless its configOptions confirm
// both wanted values. An option the agent does not offer confirms nothing.
func CheckModelAndEffort(opts []ConfigOption, model, effort string) error {
	gotModel, gotEffort := currentOption(opts, "model"), currentOption(opts, "thought_level", "effort")
	if strings.EqualFold(gotModel, model) && strings.EqualFold(gotEffort, effort) {
		return nil
	}
	return fmt.Errorf("the session runs on model %s at effort %s, not on %s at %s",
		cmp.Or(gotModel, "unknown"), cmp.Or(gotEffort, "unknown"), model, effort)
}

func currentOption(opts []ConfigOption, names ...string) string {
	for _, o := range opts {
		for _, name := range names {
			if strings.EqualFold(strings.TrimSpace(o.Category), name) || strings.EqualFold(strings.TrimSpace(o.ID), name) {
				return strings.TrimSpace(o.CurrentValue)
			}
		}
	}
	return ""
}
