//go:build sqlite_fts5

package http

import (
	"encoding/json"
	"testing"

	"nexusmail/internal/platform/cryptobox"
)

func TestMergeSealedSecretsKeepsOmittedAndClearsEmpty(t *testing.T) {
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := box.Seal([]byte(`{"act-1":{"webhook_secret":"s1"},"act-2":{"bot_token":"t1"}}`))
	if err != nil {
		t.Fatal(err)
	}

	// Partial submission: act-1 is untouched (must survive), act-2 sends an
	// explicit empty string (must clear), act-3 is new.
	merged, err := mergeSealedSecrets(box, stored, map[string]any{
		"act-2": map[string]any{"bot_token": ""},
		"act-3": map[string]any{"webhook_secret": "s3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := box.Open(merged)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]map[string]string
	if err := json.Unmarshal(plain, &result); err != nil {
		t.Fatal(err)
	}
	if result["act-1"]["webhook_secret"] != "s1" {
		t.Fatalf("omitted action's secret was destroyed: %+v", result)
	}
	if _, ok := result["act-2"]; ok {
		t.Fatalf("explicit empty string must clear the action entry: %+v", result)
	}
	if result["act-3"]["webhook_secret"] != "s3" {
		t.Fatalf("new action's secret not stored: %+v", result)
	}
}

func TestMergeSealedSecretsOnUnreadableStoredBlob(t *testing.T) {
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Ciphertext from another key/garbage: the merge starts from an empty map
	// rather than failing the whole PATCH, because the incoming values are all
	// the client can ever re-supply.
	merged, err := mergeSealedSecrets(box, []byte("not-a-sealed-envelope"), map[string]any{
		"act-1": map[string]any{"bot_token": "fresh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := box.Open(merged)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]map[string]string
	if err := json.Unmarshal(plain, &result); err != nil {
		t.Fatal(err)
	}
	if result["act-1"]["bot_token"] != "fresh" {
		t.Fatalf("incoming secrets must survive an unreadable stored blob: %+v", result)
	}
}
