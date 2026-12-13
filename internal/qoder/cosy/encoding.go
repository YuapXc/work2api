package cosy

import (
	"encoding/base64"
	"fmt"
)

const (
	customAlphabet = "_doRTgHZBKcGVjlvpC,@aFSx#DPuNJme&i*MzLOEn)sUrthbf%Y^w.(kIQyXqWA!"
	stdAlphabet    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	customPad      = '$'
)

var c2s [128]int
var wireEncoding = base64.NewEncoding(customAlphabet).WithPadding(customPad)

func init() {
	for i := range c2s {
		c2s[i] = -1
	}
	for i := 0; i < 64; i++ {
		c2s[customAlphabet[i]] = int(stdAlphabet[i])
	}
	c2s[customPad] = '='
}

func Encode(plaintext []byte) (string, error) {
	n := wireEncoding.EncodedLen(len(plaintext))
	out := make([]byte, n)
	wireEncoding.Encode(out, plaintext)
	a := n / 3
	for i := 0; i < a; i++ {
		out[i], out[n-a+i] = out[n-a+i], out[i]
	}
	return string(out), nil
}

func Decode(encoded string) ([]byte, error) {
	n := len(encoded)
	mapped := make([]byte, n)
	for i := 0; i < n; i++ {
		c := int(encoded[i])
		if c >= 128 || c2s[c] < 0 {
			return nil, fmt.Errorf("char out of custom alphabet: %d", c)
		}
		mapped[i] = byte(c2s[c])
	}
	a := n / 3
	std := string(mapped[n-a:]) + string(mapped[a:n-a]) + string(mapped[:a])
	return base64.StdEncoding.DecodeString(std)
}
