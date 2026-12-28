package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestContractsSchemasValidAndEnforceGuardrails(t *testing.T) {
	contractsDir := filepath.Join("..", "..", "contracts")
	files := []string{
		"telemetry-window.v2.schema.json",
		"vertex-ai-decision.v2.schema.json",
		"shadow-decision.v2.schema.json",
		"shadow-report.v2.schema.json",
		"marketing-calendar-runbook.v2.schema.json",
	}

	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(contractsDir, name))
		if err != nil {
			t.Fatalf("failed to read %s: %v", name, err)
		}
		var doc map[string]interface{}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", name, err)
		}
		if schema, _ := doc["$schema"].(string); schema != "http://json-schema.org/draft-07/schema#" {
			t.Fatalf("%s: expected draft-07 $schema, got %q", name, schema)
		}
	}

	// Verify vertex-ai-decision.v2.schema.json strictly bounds min_instances [1, 15] and reasoning <= 500.
	raw, err := os.ReadFile(filepath.Join(contractsDir, "vertex-ai-decision.v2.schema.json"))
	if err != nil {
		t.Fatalf("read vertex-ai-decision schema: %v", err)
	}
	var vertexSchema struct {
		AdditionalProperties bool `json:"additionalProperties"`
		Properties           struct {
			RecommendedMinInstances struct {
				Minimum float64 `json:"minimum"`
				Maximum float64 `json:"maximum"`
			} `json:"recommended_min_instances"`
			Reasoning struct {
				MaxLength float64 `json:"maxLength"`
			} `json:"reasoning"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &vertexSchema); err != nil {
		t.Fatalf("parse vertex schema: %v", err)
	}
	if vertexSchema.AdditionalProperties {
		t.Fatalf("expected additionalProperties=false")
	}
	if vertexSchema.Properties.RecommendedMinInstances.Minimum != 1 || vertexSchema.Properties.RecommendedMinInstances.Maximum != 15 {
		t.Fatalf("expected recommended_min_instances [1, 15], got [%v, %v]",
			vertexSchema.Properties.RecommendedMinInstances.Minimum,
			vertexSchema.Properties.RecommendedMinInstances.Maximum)
	}
	if vertexSchema.Properties.Reasoning.MaxLength != 500 {
		t.Fatalf("expected reasoning maxLength=500, got %v", vertexSchema.Properties.Reasoning.MaxLength)
	}
}
