package mobilebridge

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParsedMessageCarriesMIMEReferencesAsScalarJSON(t *testing.T) {
	raw := []byte("From: original@example.test\r\nMessage-ID: <child@example.test>\r\nIn-Reply-To: <parent@example.test>\r\nReferences: <root@example.test>\r\n\t<ancestor@example.test> <parent@example.test>\r\n\r\nBody")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	var references []string
	if err := json.Unmarshal([]byte(parsed.ReferencesJSON), &references); err != nil {
		t.Fatal(err)
	}
	want := []string{"<root@example.test>", "<ancestor@example.test>", "<parent@example.test>"}
	if !reflect.DeepEqual(references, want) || parsed.MessageID != "<child@example.test>" || parsed.InReplyTo != "<parent@example.test>" {
		t.Fatal("MIME ancestry was lost or reordered at the bridge")
	}
	// The bridge must expose the collection as a string, never a slice that
	// gobind would silently drop from the generated Objective-C surface.
	if field, ok := reflect.TypeOf(parsed).FieldByName("ReferencesJSON"); !ok || field.Type.Kind() != reflect.String {
		t.Fatal("ReferencesJSON is not a scalar bridge field")
	}
}

func TestParsedMessageWithoutReferencesCarriesEmptyJSONArray(t *testing.T) {
	encoded, err := ParseMIMEJSON([]byte("From: original@example.test\r\n\r\nBody"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.ReferencesJSON != "[]" {
		t.Fatal("missing References did not serialize as an empty JSON array")
	}
}
