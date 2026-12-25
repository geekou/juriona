package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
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
	if _, err := os.Stat(path); err != nil && !os.IsNotExist(err) {
		return err
	} else if os.IsNotExist(err) {
		randomBytes := make([]byte, bytes)
		if _, err := rand.Read(randomBytes); err != nil {
			return err
		}
		value := hex.EncodeToString(randomBytes)
		temporary := path + ".tmp"
		if err := os.WriteFile(temporary, []byte(value+"\n"), 0o640); err != nil {
			return err
		}
		if err := os.Rename(temporary, path); err != nil {
			_ = os.Remove(temporary)
			return err
		}
	}
	if group, lookupErr := user.LookupGroup("postgres"); lookupErr == nil {
		if gid, parseErr := strconv.Atoi(group.Gid); parseErr == nil {
			_ = os.Chown(path, os.Getuid(), gid)
		}
	}
	mode := fs.FileMode(0o640)
	// The PostgreSQL service uses the official postgres image and therefore
	// cannot join the application image's juriona group. Its password file
	// must remain readable by that service; the encryption key stays group-only.
	if name == "postgres-password" {
		mode = 0o644
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod generated secret: %w", err)
	}
	return nil
}
