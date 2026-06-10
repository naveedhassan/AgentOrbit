package internal

import (
	"crypto/rand"
	"encoding/json"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}

	plaintext := []byte("sk-my-secret-api-key")
	ciphertext, err := EncryptToken(plaintext, key)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	decrypted, err := DecryptToken(ciphertext, key)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}

	if string(decrypted) != string(plaintext) {
		t.Fatalf("round-trip mismatch: got %s, want %s", decrypted, plaintext)
	}
}

func TestDecryptTamperedCiphertext(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)

	plaintext := []byte("secret-token")
	ciphertext, err := EncryptToken(plaintext, key)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	ciphertext[len(ciphertext)-1] ^= 0xff

	if _, err := DecryptToken(ciphertext, key); err == nil {
		t.Fatal("expected error on tampered ciphertext, got nil")
	}
}

func TestCredentialStoreCRUD(t *testing.T) {
	store := newTestStore(t)

	key := make([]byte, 32)
	rand.Read(key)

	cs := NewSQLiteCredentialStore(store.db, key)

	cred := &Credential{
		ServiceName:      "zendesk",
		AuthType:         "Bearer",
		Token:            []byte("sk-zd-test-token"),
		AllowedTemplates: []string{"case-resolution", "kb-assistant"},
		Scopes:           json.RawMessage(`{"ticket:read": true}`),
	}

	if err := cs.CreateCredential(cred); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := cs.GetCredential("zendesk")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("expected credential, got nil")
	}
	if string(got.Token) != "sk-zd-test-token" {
		t.Fatalf("token mismatch: got %s, want sk-zd-test-token", got.Token)
	}
	if got.ServiceName != "zendesk" {
		t.Fatalf("service_name mismatch: got %s", got.ServiceName)
	}

	byTmpl, err := cs.ListByTemplate("case-resolution")
	if err != nil {
		t.Fatalf("list by template: %v", err)
	}
	if len(byTmpl) != 1 {
		t.Fatalf("expected 1 credential for template, got %d", len(byTmpl))
	}

	byTmpl2, err := cs.ListByTemplate("nonexistent")
	if err != nil {
		t.Fatalf("list by nonexistent template: %v", err)
	}
	if len(byTmpl2) != 0 {
		t.Fatalf("expected 0 credentials, got %d", len(byTmpl2))
	}

	if err := cs.DeleteCredential("zendesk"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	got, err = cs.GetCredential("zendesk")
	if err != nil {
		t.Fatalf("get after delete: %v", err)
	}
	if got != nil {
		t.Fatal("expected nil after delete")
	}
}
