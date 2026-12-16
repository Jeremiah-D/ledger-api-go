package ledger

import "testing"

// seedEnabledFilterRules installs two enabled rules and one disabled
// rule, with IDs chosen so ID order differs from insertion order.
func seedEnabledFilterRules(t *testing.T) *Ledger {
	t.Helper()
	l := New()
	for _, spec := range []struct {
		id      string
		enabled bool
	}{
		{"zzz-enabled", true},
		{"aaa-disabled", false},
		{"mmm-enabled", true},
	} {
		r := validJournalRule()
		r.ID = spec.id
		r.Enabled = spec.enabled
		if err := l.SetJournalRule(r); err != nil {
			t.Fatalf("SetJournalRule(%s): %v", spec.id, err)
		}
	}
	return l
}

func TestJournalRulesByEnabledTrue(t *testing.T) {
	l := seedEnabledFilterRules(t)
	got := l.JournalRulesByEnabled(true)
	if len(got) != 2 || got[0].ID != "mmm-enabled" || got[1].ID != "zzz-enabled" {
		t.Fatalf("JournalRulesByEnabled(true) = %v, want [mmm-enabled zzz-enabled]", got)
	}
	for _, r := range got {
		if !r.Enabled {
			t.Fatalf("rule %s in enabled=true list has Enabled=false", r.ID)
		}
	}
}

func TestJournalRulesByEnabledFalse(t *testing.T) {
	l := seedEnabledFilterRules(t)
	got := l.JournalRulesByEnabled(false)
	if len(got) != 1 || got[0].ID != "aaa-disabled" || got[0].Enabled {
		t.Fatalf("JournalRulesByEnabled(false) = %v, want [aaa-disabled] disabled", got)
	}
}

func TestJournalRulesByEnabledNoMatchEmptyNonNilAndCopyIsolation(t *testing.T) {
	l := New()
	r := validJournalRule()
	r.Enabled = true
	if err := l.SetJournalRule(r); err != nil {
		t.Fatalf("SetJournalRule: %v", err)
	}
	got := l.JournalRulesByEnabled(false)
	if got == nil {
		t.Fatal("JournalRulesByEnabled(false) with no match = nil, want non-nil empty slice")
	}
	if len(got) != 0 {
		t.Fatalf("JournalRulesByEnabled(false) = %v, want empty", got)
	}
	// Returned rules are copies: mutating one must not change the
	// stored rule.
	enabled := l.JournalRulesByEnabled(true)
	if len(enabled) != 1 {
		t.Fatalf("JournalRulesByEnabled(true) = %v, want 1 rule", enabled)
	}
	enabled[0].Legs[0].RateBps = 1
	enabled[0].Enabled = false
	stored, ok := l.GetJournalRule(r.ID)
	if !ok {
		t.Fatal("GetJournalRule: rule missing")
	}
	if stored.Legs[0].RateBps != 800 || !stored.Enabled {
		t.Fatalf("stored rule mutated through returned copy: %+v", stored)
	}
}
