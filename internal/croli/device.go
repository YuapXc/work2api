package croli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	deviceFileName = "device.json"
	deviceAPIBase  = "https://api.croli.net/relay/api/device"
)

// deviceIdentity 是本部署自己的 P-256 设备钥匙。Croli 用它对每个推理请求
// 验签，并把设备计入账号的设备名额（每账号 3 台）。
type deviceIdentity struct {
	Version     int    `json:"version"`
	DeviceID    string `json:"device_id"`
	PublicKey   string `json:"public_key"` // 未压缩点 0x04||X||Y 的 base64url
	PrivateKey  string `json:"private_key_pem"`
	MachineHash string `json:"machine_hash"`
	Name        string `json:"name"`
	Model       string `json:"model"`
	CreatedAt   string `json:"created_at"`

	key *ecdsa.PrivateKey
}

func loadOrCreateDevice(dir string) (*deviceIdentity, error) {
	path := filepath.Join(dir, deviceFileName)
	if raw, err := os.ReadFile(path); err == nil {
		var device deviceIdentity
		if json.Unmarshal(raw, &device) == nil && device.PrivateKey != "" {
			if key, keyErr := parseDeviceKey(device.PrivateKey); keyErr == nil {
				device.key = key
				// deviceId 必须由公钥决定：旧文件里的 deviceId 若与私钥不符，
				// 以私钥推导结果为准，避免签名与设备登记对不上。
				device.DeviceID = deviceIDFor(key)
				device.PublicKey = publicKeyFor(key)
				return &device, nil
			}
		}
		return nil, errors.New("Croli 设备文件损坏，请恢复备份，已保留原文件")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取 Croli 设备身份失败: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	publicKey := publicKeyFor(key)
	host, _ := os.Hostname()
	if host == "" {
		host = "work2api"
	}
	device := &deviceIdentity{
		Version:     1,
		DeviceID:    deviceIDFor(key),
		PublicKey:   publicKey,
		PrivateKey:  encodeDeviceKey(key),
		MachineHash: fmt.Sprintf("%x", sha256.Sum256([]byte("work2api|"+host+"|"+publicKey))),
		Name:        host + " · work2api",
		Model:       fmt.Sprintf("work2api (%s %s)", runtime.GOOS, runtime.GOARCH),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		key:         key,
	}
	if err = writeJSONFile(path, device); err != nil {
		return nil, fmt.Errorf("保存 Croli 设备身份失败: %w", err)
	}
	return device, nil
}

func parseDeviceKey(material string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(material))
	if block == nil {
		return nil, errors.New("设备私钥不是 PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("设备私钥不是 P-256")
	}
	return key, nil
}

func encodeDeviceKey(key *ecdsa.PrivateKey) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func publicKeyFor(key *ecdsa.PrivateKey) string {
	point := elliptic.Marshal(elliptic.P256(), key.PublicKey.X, key.PublicKey.Y)
	return base64.RawURLEncoding.EncodeToString(point)
}

func deviceIDFor(key *ecdsa.PrivateKey) string {
	point := elliptic.Marshal(elliptic.P256(), key.PublicKey.X, key.PublicKey.Y)
	sum := sha256.Sum256(point)
	return hex.EncodeToString(sum[:])
}

// sign 输出 DER 编码的 ECDSA 签名（base64url），与 croli-bridge 一致。
func (d *deviceIdentity) sign(message string) (string, error) {
	if d.key == nil {
		return "", errors.New("设备私钥不可用")
	}
	sum := sha256.Sum256([]byte(message))
	signature, err := ecdsa.SignASN1(rand.Reader, d.key, sum[:])
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(signature), nil
}

// signedHeaders 复刻云端要求的签名头：
// METHOD \n PATH \n 时间戳 \n 随机数 \n sha256(body) \n sha256(apiKey)。
func (d *deviceIdentity) signedHeaders(apiKey, method, path string, body []byte) (map[string]string, error) {
	timestamp := fmt.Sprintf("%d", time.Now().Unix())
	nonce := randomHex(16)
	bodySum := sha256.Sum256(body)
	keySum := sha256.Sum256([]byte(apiKey))
	message := strings.Join([]string{
		strings.ToUpper(method),
		path,
		timestamp,
		nonce,
		hex.EncodeToString(bodySum[:]),
		hex.EncodeToString(keySum[:]),
	}, "\n")
	signature, err := d.sign(message)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"x-croli-device-id": d.DeviceID,
		"x-croli-timestamp": timestamp,
		"x-croli-nonce":     nonce,
		"x-croli-signature": signature,
	}, nil
}

// register 为该账号登记本机设备。成功后账号文件会记录标记，避免每次请求重复登记。
func (rt *Runtime) registerDevice(ctx context.Context, acct *account) error {
	acct.mu.Lock()
	if acct.auth.DeviceRegistered {
		acct.mu.Unlock()
		return nil
	}
	acct.mu.Unlock()

	device := rt.device
	if device == nil {
		return errors.New("Croli 设备身份未初始化")
	}
	token, err := rt.accessToken(ctx, acct)
	if err != nil {
		return err
	}
	challenge, err := rt.deviceChallenge(ctx, token)
	if err != nil {
		return err
	}
	canonical := "croli-device-register\n" + challenge + "\n" + device.MachineHash
	signature, err := device.sign(canonical)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"deviceId":    device.DeviceID,
		"publicKey":   device.PublicKey,
		"challenge":   challenge,
		"signature":   signature,
		"keyStorage":  "keychain",
		"machineHash": device.MachineHash,
		"deviceName":  device.Name,
		"deviceModel": device.Model,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.deviceURL+"/register", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	response, err := doRequest(rt.client, request)
	if err != nil {
		return fmt.Errorf("Croli 设备登记失败: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	var decoded struct {
		Success   bool   `json:"success"`
		Error     string `json:"error"`
		Message   string `json:"message"`
		DeviceID  string `json:"deviceId"`
		DeviceUID string `json:"deviceUid"`
	}
	_ = json.Unmarshal(raw, &decoded)
	if response.StatusCode/100 != 2 || !decoded.Success {
		reason := firstText(decoded.Error, decoded.Message)
		if reason == "" {
			reason = fmt.Sprintf("HTTP %d", response.StatusCode)
		}
		switch reason {
		case "account_device_limit":
			return errors.New("这个 Croli 账号已绑定 3 台设备，请先在 Croli 设置中移除一台旧设备再重试")
		case "device_account_limit":
			return errors.New("本机已绑定过多 Croli 账号，请在 Croli 设置中清理旧账号")
		}
		return fmt.Errorf("Croli 设备登记被拒绝（HTTP %d）", response.StatusCode)
	}
	acct.mu.Lock()
	acct.auth.DeviceRegistered = true
	acct.mu.Unlock()
	if err = rt.saveCurrent(acct); err != nil {
		rt.logger.Warn("Croli 设备标记保存失败", "component", "croli.device", "error", err)
	}
	return nil
}

func (rt *Runtime) deviceChallenge(ctx context.Context, token string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.deviceURL+"/challenge", strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	response, err := doRequest(rt.client, request)
	if err != nil {
		return "", fmt.Errorf("Croli 设备挑战请求失败: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var decoded struct {
		Challenge string `json:"challenge"`
		Error     string `json:"error"`
	}
	if err = json.Unmarshal(raw, &decoded); err != nil {
		return "", fmt.Errorf("Croli 设备挑战返回非 JSON（HTTP %d）", response.StatusCode)
	}
	if response.StatusCode/100 != 2 || decoded.Challenge == "" {
		if response.StatusCode == http.StatusUnauthorized {
			return "", &authError{message: "Croli 登录已失效，请重新授权"}
		}
		return "", fmt.Errorf("Croli 设备挑战被拒绝（HTTP %d）", response.StatusCode)
	}
	return decoded.Challenge, nil
}

func firstText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
