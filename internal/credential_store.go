package internal

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"agentorbit/internal/connectors"
)

// EncryptToken seals a token with AES-GCM under the master key. The
// implementation lives in internal/connectors so credentials rows and
// connector tokens share one format.
func EncryptToken(plaintext, key []byte) ([]byte, error) {
	return connectors.EncryptToken(plaintext, key)
}

func DecryptToken(ciphertext, key []byte) ([]byte, error) {
	return connectors.DecryptToken(ciphertext, key)
}

type Credential struct {
	ServiceName      string
	AuthType         string
	Token            []byte
	AllowedTemplates []string
	Scopes           json.RawMessage
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type CredentialStore interface {
	GetCredential(service string) (*Credential, error)
	ListByTemplate(templateID string) ([]*Credential, error)
	CreateCredential(c *Credential) error
	DeleteCredential(service string) error
}

type SQLiteCredentialStore struct {
	db        *sql.DB
	masterKey []byte
}

func NewSQLiteCredentialStore(db *sql.DB, masterKey []byte) *SQLiteCredentialStore {
	return &SQLiteCredentialStore{db: db, masterKey: masterKey}
}

func (s *SQLiteCredentialStore) GetCredential(service string) (*Credential, error) {
	var cred Credential
	var encryptedToken []byte
	var allowedTemplates, scopes, createdAt, updatedAt string

	err := s.db.QueryRow(
		`SELECT service_name, auth_type, encrypted_token, allowed_templates, scopes, created_at, updated_at
		 FROM credentials WHERE service_name = ?`, service,
	).Scan(&cred.ServiceName, &cred.AuthType, &encryptedToken, &allowedTemplates, &scopes, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	cred.Token, err = DecryptToken(encryptedToken, s.masterKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt token: %w", err)
	}

	if allowedTemplates != "" {
		json.Unmarshal([]byte(allowedTemplates), &cred.AllowedTemplates)
	}
	cred.Scopes = json.RawMessage(scopes)
	cred.CreatedAt = parseTime(createdAt)
	cred.UpdatedAt = parseTime(updatedAt)
	return &cred, nil
}

func (s *SQLiteCredentialStore) ListByTemplate(templateID string) ([]*Credential, error) {
	rows, err := s.db.Query(
		`SELECT service_name, auth_type, encrypted_token, allowed_templates, scopes, created_at, updated_at
		 FROM credentials WHERE allowed_templates LIKE ?`, `%`+templateID+`%`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Credential
	for rows.Next() {
		var cred Credential
		var encryptedToken []byte
		var allowedTemplates, scopes, createdAt, updatedAt string
		if err := rows.Scan(&cred.ServiceName, &cred.AuthType, &encryptedToken, &allowedTemplates, &scopes, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		cred.Token, err = DecryptToken(encryptedToken, s.masterKey)
		if err != nil {
			return nil, fmt.Errorf("decrypt token: %w", err)
		}
		if allowedTemplates != "" {
			json.Unmarshal([]byte(allowedTemplates), &cred.AllowedTemplates)
		}
		cred.Scopes = json.RawMessage(scopes)
		cred.CreatedAt = parseTime(createdAt)
		cred.UpdatedAt = parseTime(updatedAt)
		result = append(result, &cred)
	}
	return result, rows.Err()
}

func (s *SQLiteCredentialStore) CreateCredential(c *Credential) error {
	encrypted, err := EncryptToken(c.Token, s.masterKey)
	if err != nil {
		return fmt.Errorf("encrypt token: %w", err)
	}

	allowedTemplates, _ := json.Marshal(c.AllowedTemplates)
	now := now().Format(timeFormat)

	_, err = s.db.Exec(
		`INSERT INTO credentials (service_name, auth_type, encrypted_token, allowed_templates, scopes, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.ServiceName, c.AuthType, encrypted, string(allowedTemplates), string(c.Scopes), now, now,
	)
	return err
}

func (s *SQLiteCredentialStore) DeleteCredential(service string) error {
	_, err := s.db.Exec(`DELETE FROM credentials WHERE service_name = ?`, service)
	return err
}
