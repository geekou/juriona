package db

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"strings"

	"juriona/internal/security"

	"github.com/jackc/pgx/v5/pgxpool"
)

// EnsureInitialLawyer provisions the first management-capable lawyer once.
// Existing accounts and credentials are never replaced on startup.
func EnsureInitialLawyer(ctx context.Context, pool *pgxpool.Pool, email, passwordFile string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('juriona.active-admins', 0))`); err != nil {
		return false, err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE is_admin)`).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	email = strings.TrimSpace(email)
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 {
		return false, fmt.Errorf("JURIONA_INITIAL_LAWYER_EMAIL must be a single mailbox address")
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(email)=lower($1))`, email).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, fmt.Errorf("initial lawyer email is already in use; configure an unused JURIONA_INITIAL_LAWYER_EMAIL")
	}
	password, err := initialLawyerPassword(passwordFile)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(password) == "" || len(password) < 10 {
		return false, fmt.Errorf("initial lawyer password must contain at least 10 characters and cannot be blank")
	}
	hash, ok := security.HashPassword(password)
	if !ok {
		return false, fmt.Errorf("could not hash initial lawyer password")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO users(email,display_name,password_hash,role,is_admin)
		VALUES($1,'律师',$2,'lawyer',true)`, email, hash); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func initialLawyerPassword(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil || !os.IsNotExist(err) {
		return strings.TrimRight(string(data), "\r\n"), err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return "", err
	}
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	password := hex.EncodeToString(random[:])
	file, err := os.CreateTemp(filepath.Dir(path), ".initial-lawyer-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(password + "\n")
	closeErr := file.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	// Publish only a complete file, without replacing any existing credential.
	if err := os.Link(file.Name(), path); err != nil {
		if os.IsExist(err) {
			data, err := os.ReadFile(path)
			return strings.TrimRight(string(data), "\r\n"), err
		}
		return "", err
	}
	return password, nil
}
