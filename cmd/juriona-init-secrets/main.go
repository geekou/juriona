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
	if err := ensureSecret("postgres-password", 24, "postgres", 0o644); err != nil {
		panic(err)
	}
	if err := ensureSecret("encryption-key", 32, "postgres", 0o640); err != nil {
		panic(err)
	}
	if err := ensureSecret("initial-lawyer-password", 24, "juriona", 0o640); err != nil {
		panic(err)
	}
}

func ensureSecret(name string, bytes int, groupName string, mode fs.FileMode) error {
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
	group, err := user.LookupGroup(groupName)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return err
	}
	if err := os.Chown(path, os.Getuid(), gid); err != nil {
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod generated secret: %w", err)
	}
	return nil
}
