//go:build !no_logs

package logs

import "testing"

// A JSON null element in a rule list decodes to a nil pointer; validation and
// compilation must reject it instead of panicking.
func TestProcessingRulesRejectNilRule(t *testing.T) {
	valid := &ProcessingRule{Type: MaskSequences, Name: "mask", Pattern: "secret", ReplacePlaceholder: "***"}
	for _, rules := range [][]*ProcessingRule{{nil}, {valid, nil}} {
		if err := ValidateProcessingRules(rules); err == nil {
			t.Fatalf("ValidateProcessingRules(%v) = nil, want an error", rules)
		}
		if err := CompileProcessingRules(rules); err == nil {
			t.Fatalf("CompileProcessingRules(%v) = nil, want an error", rules)
		}
	}
}
