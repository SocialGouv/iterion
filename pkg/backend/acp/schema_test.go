package acp

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestQualificationFixtureUsesThePinnedV2Schema(t *testing.T) {
	raw, err := os.ReadFile("testdata/schema-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != SchemaSHA256 {
		t.Fatal("schema changed without updating the qualification reference")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	const uri = "https://fixture.invalid/acp-v2"
	if err := compiler.AddResource(uri, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(uri + "#/$defs/SessionUpdate")
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.Open("testdata/q02-completion.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	scanner := bufio.NewScanner(input)
	for line := 1; scanner.Scan(); line++ {
		var step struct {
			Update json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			t.Fatal(err)
		}
		if len(step.Update) == 0 {
			continue
		}
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(step.Update))
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); err != nil {
			t.Fatalf("fixture line %d violates the pinned protocol: %v", line, err)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	// Negative control: a valid JSON object that is NOT an ACP v2 message.
	if schema.Validate(map[string]any{"sessionUpdate": "agent_message", "content": []any{}}) == nil {
		t.Fatal("schema accepted an agent message without its identity")
	}
}
