package httpapi

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"juriona/internal/security"
)

func (a *API) createBackup(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var id, jobID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err = tx.QueryRow(r.Context(), `INSERT INTO backup_runs(initiated_by,status) VALUES($1,'queued') RETURNING id`, user.ID).Scan(&id); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('backup',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"backupId": id})).Scan(&jobID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "backup", &id, map[string]any{"job_id": jobID})
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "jobId": jobID, "status": "queued"})
}

func (a *API) listBackups(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	if user.Role != "admin" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "admin role is required")
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,status,coalesce(sha256,''),coalesce(error_message,''),created_at,completed_at FROM backup_runs ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var status, sha, errorMessage string
		var created, completed *time.Time
		if err := rows.Scan(&id, &status, &sha, &errorMessage, &created, &completed); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "status": status, "sha256": sha, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getBackup(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "backupID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid backup id")
		return
	}
	user, _ := currentUser(r.Context())
	if user.Role != "admin" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "admin role is required")
		return
	}
	var status, dbPath, attachmentPath, manifest, sha, errorMessage string
	var created, completed *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT status,coalesce(database_dump_path,''),coalesce(attachment_archive_path,''),coalesce(manifest_path,''),coalesce(sha256,''),coalesce(error_message,''),created_at,completed_at FROM backup_runs WHERE id=$1`, id).Scan(&status, &dbPath, &attachmentPath, &manifest, &sha, &errorMessage, &created, &completed)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "backup not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status, "artifactsReady": status == "succeeded" && dbPath != "" && attachmentPath != "" && manifest != "", "sha256": sha, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed})
}

func (a *API) createRestore(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	if user.Role != "admin" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "admin role is required")
		return
	}
	var input struct {
		BackupID uuid.UUID `json:"backupId"`
	}
	if err := decodeJSON(r, &input); err != nil || input.BackupID == uuid.Nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "backupId is required")
		return
	}
	var id, jobID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var backupStatus string
	if err = tx.QueryRow(r.Context(), `SELECT status FROM backup_runs WHERE id=$1 FOR SHARE`, input.BackupID).Scan(&backupStatus); err != nil {
		writeError(w, r, http.StatusNotFound, "BACKUP_NOT_FOUND", "backup not found")
		return
	}
	if backupStatus != "succeeded" {
		writeError(w, r, http.StatusConflict, "BACKUP_NOT_READY", "only a succeeded backup can be restored")
		return
	}
	if err = tx.QueryRow(r.Context(), `INSERT INTO restore_runs(initiated_by,backup_run_id,status) VALUES($1,$2,'queued') RETURNING id`, user.ID, input.BackupID).Scan(&id); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('restore',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"restoreId": id, "backupId": input.BackupID})).Scan(&jobID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "restore", &id, map[string]any{"backup_id": input.BackupID, "job_id": jobID})
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "jobId": jobID, "status": "queued", "mode": "isolated_validation"})
}

func (a *API) listRestores(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	if user.Role != "admin" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "admin role is required")
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,backup_run_id,status,coalesce(error_message,''),created_at,completed_at FROM restore_runs ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var backupID *uuid.UUID
		var status, errorMessage string
		var created, completed *time.Time
		if err := rows.Scan(&id, &backupID, &status, &errorMessage, &created, &completed); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "backupId": backupID, "status": status, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getRestore(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "restoreID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid restore id")
		return
	}
	user, _ := currentUser(r.Context())
	if user.Role != "admin" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "admin role is required")
		return
	}
	var backupID *uuid.UUID
	var status, errorMessage string
	var created, completed *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT backup_run_id,status,coalesce(error_message,''),created_at,completed_at FROM restore_runs WHERE id=$1`, id).Scan(&backupID, &status, &errorMessage, &created, &completed)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "restore not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "backupId": backupID, "status": status, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed, "mode": "isolated_validation"})
}

// approveRestore is intentionally conservative. The current restore worker
// validates a backup in an isolated temporary directory and never switches
// the production database. Keeping the approval route explicit prevents a
// caller from mistaking a validation result for a production restore.
func (a *API) approveRestore(w http.ResponseWriter, r *http.Request) {
	restoreID, err := uuid.Parse(chi.URLParam(r, "restoreID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid restore id")
		return
	}
	var input struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "CONFIRMATION_REQUIRED", "restore approval requires confirmed=true")
		return
	}
	user, _ := currentUser(r.Context())
	var status string
	var backupID *uuid.UUID
	if err := a.DB.QueryRow(r.Context(), `SELECT status,backup_run_id FROM restore_runs WHERE id=$1`, restoreID).Scan(&status, &backupID); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "restore not found")
		return
	}
	a.audit(r.Context(), &user.ID, "approve_attempt", "restore", &restoreID, map[string]any{"backup_id": backupID, "status": status})
	if status != "awaiting_approval" {
		writeError(w, r, http.StatusConflict, "RESTORE_NOT_AWAITING_APPROVAL", "restore is not awaiting approval")
		return
	}
	writeError(w, r, http.StatusNotImplemented, "PRODUCTION_RESTORE_DISABLED", "production database switching is disabled; only isolated validation is supported")
}

func (a *API) runBackupJob(ctx context.Context, payload []byte) error {
	var input struct {
		BackupID uuid.UUID `json:"backupId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	managerInfo, infoErr := a.secretManager().Info(ctx)
	if infoErr != nil || !managerInfo.Configured {
		return fmt.Errorf("backup encryption key is not configured")
	}
	_, _ = a.DB.Exec(ctx, `UPDATE backup_runs SET status='running' WHERE id=$1`, input.BackupID)
	dir := filepath.Join(a.Config.BackupDir, input.BackupID.String())
	if err := validateBackupRoots(a.Config.FileStorageDir, a.Config.BackupDir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			_ = os.RemoveAll(dir)
		}
	}()
	dataKey := make([]byte, 32)
	if _, err := rand.Read(dataKey); err != nil {
		return err
	}
	plainDump := filepath.Join(dir, "database.dump.plain")
	dbDump := filepath.Join(dir, "database.dump.enc")
	cmdArgs := []string{"--format=custom", "--file", plainDump}
	cmdEnv := os.Environ()
	databaseURL, parseErr := url.Parse(a.Config.DatabaseURL)
	if parseErr != nil || databaseURL.User == nil {
		return fmt.Errorf("invalid database URL")
	}
	var pgPassFile string
	if password, ok := databaseURL.User.Password(); ok {
		passFile, passErr := os.CreateTemp(dir, ".pgpass-")
		if passErr != nil {
			return passErr
		}
		pgPassFile = passFile.Name()
		defer os.Remove(pgPassFile)
		if err := passFile.Chmod(0600); err != nil {
			passFile.Close()
			return err
		}
		databaseName := strings.TrimPrefix(databaseURL.Path, "/")
		port := databaseURL.Port()
		if port == "" {
			port = "5432"
		}
		line := strings.Join([]string{"*", port, pgPassEscape(databaseName), pgPassEscape(databaseURL.User.Username()), pgPassEscape(password)}, ":") + "\n"
		if _, err := passFile.WriteString(line); err != nil {
			passFile.Close()
			return err
		}
		if err := passFile.Close(); err != nil {
			return err
		}
		cmdEnv = append(cmdEnv, "PGPASSFILE="+pgPassFile)
		databaseURL.User = url.User(databaseURL.User.Username())
	}
	cmdArgs = append(cmdArgs, databaseURL.String())
	cmd := exec.CommandContext(ctx, "pg_dump", cmdArgs...)
	cmd.Env = cmdEnv
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pg_dump: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := security.EncryptFile(plainDump, dbDump, dataKey); err != nil {
		return err
	}
	_ = os.Remove(plainDump)
	plainArchive := filepath.Join(dir, "attachments.tar.gz.plain")
	archive := filepath.Join(dir, "attachments.tar.gz.enc")
	if err := tarGzDir(a.Config.FileStorageDir, plainArchive); err != nil {
		return err
	}
	if err := security.EncryptFile(plainArchive, archive, dataKey); err != nil {
		return err
	}
	_ = os.Remove(plainArchive)
	sealedKey, keyVersion, err := a.sealSecret(ctx, string(dataKey))
	if err != nil {
		return err
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	manifest := map[string]any{"backupId": input.BackupID, "createdAt": time.Now().UTC(), "databaseDump": dbDump, "attachments": archive, "encryption": "AES-256-GCM-CHUNKED", "encryptionKeyVersion": keyVersion, "requiresEncryptionKey": true}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, data, 0640); err != nil {
		return err
	}
	hash, err := hashFiles(dbDump, archive, manifestPath)
	if err != nil {
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE backup_runs SET status='succeeded',database_dump_path=$1,attachment_archive_path=$2,manifest_path=$3,sha256=$4,encrypted_data_key=$5,encryption_key_version=$6,completed_at=now() WHERE id=$7`, dbDump, archive, manifestPath, hash, sealedKey, keyVersion, input.BackupID)
	if err == nil {
		completed = true
	}
	return err
}

func validateBackupRoots(fileRoot, backupRoot string) error {
	files, err := filepath.Abs(fileRoot)
	if err != nil {
		return err
	}
	backups, err := filepath.Abs(backupRoot)
	if err != nil {
		return err
	}
	if relative, err := filepath.Rel(files, backups); err == nil && (relative == "." || !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return fmt.Errorf("backup directory must not be inside file storage directory")
	}
	if relative, err := filepath.Rel(backups, files); err == nil && (relative == "." || !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return fmt.Errorf("file storage directory must not be inside backup directory")
	}
	return nil
}

func pgPassEscape(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ":", `\:`)
	return strings.ReplaceAll(value, "\n", `\n`)
}

func (a *API) runRestoreJob(ctx context.Context, payload []byte) error {
	var input struct {
		RestoreID uuid.UUID `json:"restoreId"`
		BackupID  uuid.UUID `json:"backupId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	_, _ = a.DB.Exec(ctx, `UPDATE restore_runs SET status='validating' WHERE id=$1`, input.RestoreID)
	var dbDump, archive, manifest, expectedHash string
	var sealedKey []byte
	var keyVersion string
	err := a.DB.QueryRow(ctx, `SELECT database_dump_path,attachment_archive_path,manifest_path,coalesce(sha256,''),encrypted_data_key,coalesce(encryption_key_version,'') FROM backup_runs WHERE id=$1 AND status='succeeded'`, input.BackupID).Scan(&dbDump, &archive, &manifest, &expectedHash, &sealedKey, &keyVersion)
	if err != nil {
		return err
	}
	if expectedHash != "" {
		actualHash, hashErr := hashFiles(dbDump, archive, manifest)
		if hashErr != nil {
			return hashErr
		}
		if actualHash != expectedHash {
			return fmt.Errorf("backup artifact checksum mismatch")
		}
	}
	tmpDir, err := os.MkdirTemp("", "juriona-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	plainDump := dbDump
	plainArchive := archive
	if len(sealedKey) > 0 {
		keyText, keyErr := a.openSecret(ctx, sealedKey, keyVersion)
		if keyErr != nil {
			return keyErr
		}
		plainDump = filepath.Join(tmpDir, "database.dump")
		plainArchive = filepath.Join(tmpDir, "attachments.tar.gz")
		if err := security.DecryptFile(dbDump, plainDump, []byte(keyText)); err != nil {
			return err
		}
		if err := security.DecryptFile(archive, plainArchive, []byte(keyText)); err != nil {
			return err
		}
	}
	if output, err := exec.CommandContext(ctx, "pg_restore", "--list", plainDump).CombinedOutput(); err != nil {
		return fmt.Errorf("pg_restore validation: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := validateTarGz(plainArchive); err != nil {
		return err
	}
	if _, err := os.Stat(manifest); err != nil {
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE restore_runs SET status='succeeded',completed_at=now() WHERE id=$1`, input.RestoreID)
	return err
}

func tarGzDir(root, dest string) error {
	file, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer file.Close()
	gz := gzip.NewWriter(file)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	return filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic links are not allowed in backup attachments: %s", path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeSymlink || header.Typeflag == tar.TypeLink {
			return fmt.Errorf("archive links are not allowed")
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		src.Close()
		return copyErr
	})
}
func validateTarGz(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeSymlink || header.Typeflag == tar.TypeLink {
			return fmt.Errorf("archive links are not allowed")
		}
		cleanName := filepath.Clean(filepath.FromSlash(header.Name))
		if filepath.IsAbs(header.Name) || cleanName == ".." || strings.HasPrefix(cleanName, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe archive path")
		}
	}
	return nil
}
func hashFiles(paths ...string) (string, error) {
	hash := sha256.New()
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(hash, file)
		file.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
