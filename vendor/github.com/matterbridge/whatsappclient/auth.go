package whatsappclient

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	pbkdf2Iterations = 600000
	pbkdf2KeyLen     = 32
	pbkdf2SaltLen    = 16
)

const createAuthTableSQL = `
CREATE TABLE IF NOT EXISTS whatsappclient_auth (
	jid TEXT PRIMARY KEY,
	password_hash TEXT NOT NULL
);`

func ensureAuthTable(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, createAuthTableSQL)
	if err != nil {
		return fmt.Errorf("whatsappclient: create auth table: %w", err)
	}

	return nil
}

func generatePassword() (string, error) {
	buf := make([]byte, 24)

	_, err := rand.Read(buf)
	if err != nil {
		return "", fmt.Errorf("whatsappclient: generate password: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, pbkdf2SaltLen)

	_, err := rand.Read(salt)
	if err != nil {
		return "", fmt.Errorf("whatsappclient: generate password salt: %w", err)
	}

	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, pbkdf2KeyLen)
	if err != nil {
		return "", fmt.Errorf("whatsappclient: derive password key: %w", err)
	}

	return "pbkdf2-sha256$" +
		base64.RawStdEncoding.EncodeToString(salt) + "$" +
		base64.RawStdEncoding.EncodeToString(key), nil
}

func verifyPasswordHash(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 3 || parts[0] != "pbkdf2-sha256" {
		return false
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil || len(salt) == 0 {
		return false
	}

	expected, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(expected) == 0 {
		return false
	}

	actual, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, len(expected))
	if err != nil {
		return false
	}

	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func readDevicePasswordHash(ctx context.Context, db *sql.DB, jid string) (string, bool, error) {
	err := ensureAuthTable(ctx, db)
	if err != nil {
		return "", false, err
	}

	var storedHash string

	err = db.QueryRowContext(ctx, `SELECT password_hash FROM whatsappclient_auth WHERE jid = ?`, jid).Scan(&storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("whatsappclient: read device password: %w", err)
	}

	return storedHash, true, nil
}

func restoreDevicePasswordHash(ctx context.Context, db *sql.DB, jid, prevHash string, hadPrev bool) error {
	if hadPrev {
		_, err := db.ExecContext(ctx,
			`INSERT INTO whatsappclient_auth (jid, password_hash) VALUES (?, ?)
			 ON CONFLICT(jid) DO UPDATE SET password_hash = excluded.password_hash`,
			jid, prevHash,
		)
		if err != nil {
			return fmt.Errorf("whatsappclient: restore device password: %w", err)
		}

		return nil
	}

	_, err := db.ExecContext(ctx, `DELETE FROM whatsappclient_auth WHERE jid = ?`, jid)
	if err != nil {
		return fmt.Errorf("whatsappclient: delete rolled-back device password: %w", err)
	}

	return nil
}

func saveDevicePassword(ctx context.Context, db *sql.DB, jid, password string) error {
	if strings.TrimSpace(password) == "" {
		return ErrInvalidPassword
	}

	err := ensureAuthTable(ctx, db)
	if err != nil {
		return err
	}

	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	_, err = db.ExecContext(ctx,
		`INSERT INTO whatsappclient_auth (jid, password_hash) VALUES (?, ?)
		 ON CONFLICT(jid) DO UPDATE SET password_hash = excluded.password_hash`,
		jid, hash,
	)
	if err != nil {
		return fmt.Errorf("whatsappclient: save device password: %w", err)
	}

	return nil
}

func verifyDevicePassword(ctx context.Context, db *sql.DB, jid, password string) error {
	if strings.TrimSpace(password) == "" {
		return ErrInvalidPassword
	}

	err := ensureAuthTable(ctx, db)
	if err != nil {
		return err
	}

	var storedHash string

	err = db.QueryRowContext(ctx, `SELECT password_hash FROM whatsappclient_auth WHERE jid = ?`, jid).Scan(&storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPasswordNotSet
	}

	if err != nil {
		return fmt.Errorf("whatsappclient: read device password: %w", err)
	}

	if !verifyPasswordHash(password, storedHash) {
		return ErrInvalidPassword
	}

	return nil
}
