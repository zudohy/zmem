package llm

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// TestExtractionGoldenSet pins the extraction contract: spans must be proven
// for inserts, update/delete must reference an existing memory, and a dangling
// operation demotes to an insert and therefore falls back to span proof.
func TestExtractionGoldenSet(t *testing.T) {
	raw, err := os.ReadFile("testdata/extraction_golden.json")
	if err != nil {
		t.Fatalf("read golden set: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cases []struct {
		Name     string   `json:"name"`
		Content  string   `json:"content"`
		Response Result   `json:"response"`
		WantKept []string `json:"want_kept"`
		WantOps  []string `json:"want_ops"`
	}
	if err := decoder.Decode(&cases); err != nil {
		t.Fatalf("decode golden set: %v", err)
	}
	if len(cases) == 0 {
		t.Fatalf("golden set is empty")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			result := tc.Response
			validateResult(tc.Content, &result)
			gotTexts := make([]string, 0, len(result.Atoms))
			gotOps := make([]string, 0, len(result.Atoms))
			for _, atom := range result.Atoms {
				gotTexts = append(gotTexts, atom.Text)
				gotOps = append(gotOps, atom.Operation)
			}
			if !reflect.DeepEqual(gotTexts, tc.WantKept) {
				t.Fatalf("kept atoms = %v, want %v", gotTexts, tc.WantKept)
			}
			if !reflect.DeepEqual(gotOps, tc.WantOps) {
				t.Fatalf("operations = %v, want %v", gotOps, tc.WantOps)
			}
		})
	}
}
