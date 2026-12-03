package account

import (
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 文件存储密钥（服务器友好，不依赖 macOS Keychain）
// 路径: <DataRoot>/secrets/<id>.token
//
// 兼容从 QCCG Keychain 导出的值：
// - 明文 JSON: {"device_token":"dt-...","refresh_token":"drt-..."}
// - PAT 明文
// - go-keyring 前缀: go-keyring-base64:<base64>

const keyringPrefix = "go-keyring-base64:"

type pendingSecret struct{ previous, next string }

var pendingRenewals = map[string]pendingSecret{}

func secretsDir() (string, error) {
	d := SecretsDir()
	return d, os.MkdirAll(d, 0700)
}

func secretPath(accountID string) (string, error) {
	d, err := secretsDir()
	if err != nil {
		return "", err
	}
	id := SanitizeID(accountID)
	if id == "" {
		return "", fmt.Errorf("empty account id")
	}
	return filepath.Join(d, id+".token"), nil
}

func normalizeSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, keyringPrefix) {
		enc := strings.TrimPrefix(s, keyringPrefix)
		if b, err := base64.StdEncoding.DecodeString(enc); err == nil {
			s = strings.TrimSpace(string(b))
		} else if b, err := base64.RawStdEncoding.DecodeString(enc); err == nil {
			s = strings.TrimSpace(string(b))
		} else if b, err := base64.URLEncoding.DecodeString(enc); err == nil {
			s = strings.TrimSpace(string(b))
		}
	}
	return s
}

func SaveSecret(accountID, secret string) error {
	mu.Lock()
	defer mu.Unlock()
	path, err := secretPath(accountID)
	if err != nil {
		return err
	}
	if err := writeAtomic(path, []byte(normalizeSecret(secret))); err != nil {
		return err
	}
	delete(pendingRenewals, path)
	return nil
}

func SecretAge(id string) (time.Duration, error) {
	p, e := secretPath(id)
	if e != nil {
		return 0, e
	}
	st, e := os.Stat(p)
	if e != nil {
		return 0, e
	}
	return time.Since(st.ModTime()), nil
}

// CAS avoids overwriting a newer import or resurrecting a deleted account.
func RotateSecret(id, previous, next string) error {
	mu.Lock()
	defer mu.Unlock()
	d, e := dir()
	if e != nil {
		return e
	}
	if _, e = os.Stat(filepath.Join(d, SanitizeID(id)+".json")); e != nil {
		return e
	}
	p, e := secretPath(id)
	if e != nil {
		return e
	}
	raw, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	if normalizeSecret(string(raw)) != previous {
		return fmt.Errorf("账号凭据已改变，请重新检查")
	}
	pendingRenewals[p] = pendingSecret{previous, normalizeSecret(next)}
	return savePendingRenewal(p, pendingRenewals[p])
}

func savePendingRenewal(path string, pending pendingSecret) error {
	for range 3 {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) || err == nil && normalizeSecret(string(raw)) != pending.previous {
			delete(pendingRenewals, path)
			return fmt.Errorf("账号凭据已改变，请重新检查")
		}
		if err == nil && writeAtomic(path, []byte(pending.next)) == nil {
			delete(pendingRenewals, path)
			return nil
		}
	}
	log.Printf("Qoder 续期已生效，凭据文件保存失败，将在下次使用时重试")
	return nil
}

func FlushPendingRenewal(id string) bool {
	mu.Lock()
	defer mu.Unlock()
	path := filepath.Join(SecretsDir(), SanitizeID(id)+".token")
	if pending, ok := pendingRenewals[path]; ok {
		return savePendingRenewal(path, pending) == nil
	}
	return false
}

func GetSecret(accountID string) (string, error) {
	path, err := secretPath(accountID)
	if err != nil {
		return "", err
	}
	mu.Lock()
	defer mu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			delete(pendingRenewals, path)
		}
		return "", fmt.Errorf("secret get %s: %w", accountID, err)
	}
	s := normalizeSecret(string(data))
	if s == "" {
		return "", fmt.Errorf("empty secret for %s", accountID)
	}
	if pending, ok := pendingRenewals[path]; ok {
		if pending.previous == s {
			return pending.next, nil
		}
		delete(pendingRenewals, path)
	}
	// Compatibility decoding is read-only: never overwrite a concurrently rotated
	// credential from a quota/catalog read or during a coordinated backup.
	return s, nil
}

func DeleteSecret(accountID string) error {
	mu.Lock()
	defer mu.Unlock()
	path, err := secretPath(accountID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(pendingRenewals, path)
	return nil
}

// HasSecret 判断账号是否已有可用凭证文件
func HasSecret(accountID string) bool {
	_, err := GetSecret(accountID)
	return err == nil
}
