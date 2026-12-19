package security

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SecretManager is the boundary used by the application for credentials and
// backup data keys. The local implementation is deliberately small and is
// intended for development only; production should use Vault Transit or
// another implementation backed by the organization's KMS.
type SecretManager interface {
	Seal(ctx context.Context, plaintext string) ([]byte, string, error)
	Open(ctx context.Context, ciphertext []byte, keyVersion string) (string, error)
	Rotate(ctx context.Context) (string, error)
	Info(ctx context.Context) (ManagerInfo, error)
}

type ManagerInfo struct {
	Mode        string `json:"mode"`
	KeyVersion  string `json:"keyVersion"`
	Rotatable   bool   `json:"rotatable"`
	Configured  bool   `json:"configured"`
	Description string `json:"description"`
}

type ManagerConfig struct {
	Mode           string
	EncryptionKey  string
	VaultAddress   string
	VaultToken     string
	VaultKey       string
	VaultNamespace string
}

// NewSecretManager creates the configured credential provider. An empty mode
// means local for backwards compatibility with existing development setups.
func NewSecretManager(config ManagerConfig) (SecretManager, error) {
	mode := strings.ToLower(strings.TrimSpace(config.Mode))
	if mode == "" || mode == "local" || mode == "local_aes_gcm" {
		return NewLocalSecretManager(config.EncryptionKey), nil
	}
	if mode != "vault" && mode != "vault_transit" {
		return nil, fmt.Errorf("unsupported secret manager %q", config.Mode)
	}
	return NewVaultTransitManager(config.VaultAddress, config.VaultToken, config.VaultKey, config.VaultNamespace)
}

type LocalSecretManager struct {
	masterKey string
}

func NewLocalSecretManager(masterKey string) *LocalSecretManager {
	return &LocalSecretManager{masterKey: masterKey}
}

func (m *LocalSecretManager) Seal(_ context.Context, plaintext string) ([]byte, string, error) {
	ciphertext, err := Seal(m.masterKey, plaintext)
	return ciphertext, "local-v1", err
}

func (m *LocalSecretManager) Open(_ context.Context, ciphertext []byte, _ string) (string, error) {
	return Open(m.masterKey, ciphertext)
}

func (m *LocalSecretManager) Rotate(_ context.Context) (string, error) {
	return "", fmt.Errorf("local AES-GCM key rotation requires an external KMS or Vault Transit provider")
}

func (m *LocalSecretManager) Info(_ context.Context) (ManagerInfo, error) {
	return ManagerInfo{
		Mode:        "local_aes_gcm",
		KeyVersion:  "local-v1",
		Rotatable:   false,
		Configured:  m.masterKey != "",
		Description: "development-only AES-GCM key from JURIONA_ENCRYPTION_KEY",
	}, nil
}

type VaultTransitManager struct {
	client    *http.Client
	address   string
	token     string
	key       string
	namespace string
}

func NewVaultTransitManager(address, token, key, namespace string) (*VaultTransitManager, error) {
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" || token == "" || key == "" {
		return nil, fmt.Errorf("VAULT_ADDR, VAULT_TOKEN and VAULT_TRANSIT_KEY are required")
	}
	parsed, err := url.Parse(address)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("VAULT_ADDR must be an absolute HTTP(S) URL")
	}
	return &VaultTransitManager{
		client:    &http.Client{},
		address:   address,
		token:     token,
		key:       key,
		namespace: strings.TrimSpace(namespace),
	}, nil
}

func (m *VaultTransitManager) Seal(ctx context.Context, plaintext string) ([]byte, string, error) {
	response, err := m.request(ctx, http.MethodPost, "/v1/transit/encrypt/"+url.PathEscape(m.key), map[string]any{
		"plaintext": base64.StdEncoding.EncodeToString([]byte(plaintext)),
	})
	if err != nil {
		return nil, "", err
	}
	var payload struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response, &payload); err != nil {
		return nil, "", fmt.Errorf("decode Vault encrypt response: %w", err)
	}
	if payload.Data.Ciphertext == "" {
		return nil, "", fmt.Errorf("Vault encrypt response did not contain ciphertext")
	}
	return []byte(payload.Data.Ciphertext), fmt.Sprintf("vault-v%d", payload.Data.KeyVersion), nil
}

func (m *VaultTransitManager) Open(ctx context.Context, ciphertext []byte, _ string) (string, error) {
	response, err := m.request(ctx, http.MethodPost, "/v1/transit/decrypt/"+url.PathEscape(m.key), map[string]any{
		"ciphertext": string(ciphertext),
	})
	if err != nil {
		return "", err
	}
	var payload struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response, &payload); err != nil {
		return "", fmt.Errorf("decode Vault decrypt response: %w", err)
	}
	plaintext, err := base64.StdEncoding.DecodeString(payload.Data.Plaintext)
	if err != nil {
		return "", fmt.Errorf("decode Vault plaintext: %w", err)
	}
	return string(plaintext), nil
}

func (m *VaultTransitManager) Rotate(ctx context.Context) (string, error) {
	if _, err := m.request(ctx, http.MethodPost, "/v1/transit/keys/"+url.PathEscape(m.key)+"/rotate", nil); err != nil {
		return "", err
	}
	info, err := m.Info(ctx)
	if err != nil {
		return "vault-rotated", nil
	}
	return info.KeyVersion, nil
}

func (m *VaultTransitManager) Info(ctx context.Context) (ManagerInfo, error) {
	response, err := m.request(ctx, http.MethodGet, "/v1/transit/keys/"+url.PathEscape(m.key), nil)
	if err != nil {
		return ManagerInfo{}, err
	}
	var payload struct {
		Data struct {
			LatestVersion int `json:"latest_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response, &payload); err != nil {
		return ManagerInfo{}, fmt.Errorf("decode Vault key response: %w", err)
	}
	return ManagerInfo{
		Mode:        "vault_transit",
		KeyVersion:  fmt.Sprintf("vault-v%d", payload.Data.LatestVersion),
		Rotatable:   true,
		Configured:  true,
		Description: "Vault Transit envelope encryption",
	}, nil
}

func (m *VaultTransitManager) request(ctx context.Context, method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(data))
	}
	request, err := http.NewRequestWithContext(ctx, method, m.address+path, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("X-Vault-Token", m.token)
	if m.namespace != "" {
		request.Header.Set("X-Vault-Namespace", m.namespace)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := m.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if readErr != nil {
		return nil, readErr
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("Vault Transit HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}
