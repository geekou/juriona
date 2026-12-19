package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const secretDirectory = "/run/juriona/secrets"

func main() {
	if err := os.MkdirAll(secretDirectory, 0o755); err != nil {
		panic(err)
	}
	if err := ensureSecret("postgres-password", 24); err != nil {
		panic(err)
	}
	if err := ensureSecret("encryption-key", 32); err != nil {
		panic(err)
	}
}

func ensureSecret(name string, bytes int) error {
	path := filepath.Join(secretDirectory, name)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	randomBytes := make([]byte, bytes)
	if _, err := rand.Read(randomBytes); err != nil {
		return err
	}
	value := hex.EncodeToString(randomBytes)
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, []byte(value+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Chmod(path, fs.FileMode(0o644)); err != nil {
		return fmt.Errorf("chmod generated secret: %w", err)
	}
	return nil
}
