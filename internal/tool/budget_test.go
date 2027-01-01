package tool

import (
	"encoding/json"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/knowledge"
	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
)

// TestCatalogTokenBudget guards the per-turn token cost: the whole tool catalog
// ships in EVERY request to a small local model, so it must stay lean.
func TestCatalogTokenBudget(t *testing.T) {
	c := config.Default()
	c.Workspace = "."
	pol, _ := policy.New(c)
	kb, _ := knowledge.Open("")
	reg := NewRegistry(
		NewFile(pol, nil, nil), NewRun(pol, nil, 0, 0, ""), NewGit(pol, nil, 0, false),
		NewWeb(nil, false), NewHelp(kb, nil), NewCalc(),
	)
	b, _ := json.Marshal(reg.OpenAITools())
	t.Logf("tool catalog: %d bytes (~%d tokens)", len(b), len(b)/4)
	// Raised from 4200 when git gained clone/fetch/pull/push/remote: five actions
	// with their params cost 327 bytes even with every note trimmed to the few
	// words that carry weight ("(ff-only)", "(PUBLISHES; never force)"). That is
	// the price of the capability, not description sprawl — so the ceiling moves
	// by what it actually cost and no more. The headroom is deliberately thin:
	// the next tool to grow should have to justify itself the same way.
	//
	// Raised from 4600 to fit file query: the catalog was at 4554, and the
	// action with its select param and a 40-byte note adds 106. It replaces a shell pipeline per JSON/YAML
	// lookup (Get-Content | ConvertFrom-Json, jq) — each a run call, an
	// approval prompt and often the whole file in context — with one read-only
	// call that returns just the value.
	const maxBytes = 4660 // ~1165 tokens
	if len(b) > maxBytes {
		t.Errorf("catalog = %d bytes (~%d tok), over the %d-byte budget — trim a tool description", len(b), len(b)/4, maxBytes)
	}
}
