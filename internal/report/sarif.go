package report

import (
	"encoding/json"
	"io"
	"net/url"
	"path/filepath"

	"github.com/MohamedElGourany/drydock/internal/check"
)

// SARIF writes the findings in the format that code scanning tools read, in
// version 2.1.0.
func SARIF(w io.Writer, r *check.Report) error {
	type object = map[string]any
	var rules []object
	index := map[string]int{}
	for i, rule := range check.Rules {
		index[rule.Name] = i
		rules = append(rules, object{"id": rule.Name, "shortDescription": object{"text": rule.Meaning}})
	}
	results := []object{}
	for _, m := range r.Migrations {
		for _, f := range m.Findings {
			result := object{
				"ruleId": f.Rule, "ruleIndex": index[f.Rule], "level": string(f.Level),
				"message": object{"text": f.Title + ". " + f.Detail},
				"locations": []object{{"physicalLocation": object{
					"artifactLocation": object{"uri": (&url.URL{Path: filepath.ToSlash(filepath.Clean(m.Path))}).String()},
					"region":           object{"startLine": max(f.Line, 1)},
				}}},
				// So that a finding counts as the same one when lines move.
				"partialFingerprints": object{"drydock/v1": m.Name + "/" + f.Rule + "/" + f.Table},
			}
			if f.Allowed != "" {
				result["suppressions"] = []object{{"kind": "external", "justification": f.Allowed}}
			}
			results = append(results, result)
		}
	}
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(object{
		"$schema": "https://json.schemastore.org/sarif-2.1.0.json",
		"version": "2.1.0",
		"runs": []object{{
			"tool": object{"driver": object{
				"name": "Drydock", "informationUri": "https://github.com/MohamedElGourany/drydock", "rules": rules,
			}},
			"results": results,
		}},
	})
}
