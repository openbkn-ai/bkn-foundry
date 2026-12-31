// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import (
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
)

func TestMessageBundles(t *testing.T) {
	i18n.RegisterI18n(&ErrorMessagesEnUS)
	i18n.RegisterI18n(&ErrorMessagesZhCN)
	if err := i18n.ValidateMessageBundles(); err != nil {
		t.Fatal(err)
	}

	// The compact notices speak of object types without data only where there are some.
	for _, language := range []i18n.Language{i18n.AmericanEnglish, i18n.SimplifiedChinese} {
		for _, key := range []string{"KnDetailCompact", "KnDetailCompactScoped"} {
			for count, want := range map[int]bool{0: false, 2: true} {
				text, err := i18n.Render(language, "agentRetrieval.Detail."+key, map[string]any{"Arg6": count})
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(text, "status=no_data") != want || strings.TrimSpace(text) != text {
					t.Errorf("%s %s with %d: %s", language, key, count, text)
				}
			}
		}
	}
}
