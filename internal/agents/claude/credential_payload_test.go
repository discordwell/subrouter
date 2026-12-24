package claude

import (
	"strings"
	"testing"
)

const validCredentialPayload = `{"claudeAiOauth":{"accessToken":"sk-ant-oat-secret","refreshToken":"sk-ant-ort-secret","expiresAt":1799999999999}}`

// The proxy knows a login that cannot be read by this phrase.
func TestAnUnreadableCredentialSaysSo(t *testing.T) {
	_, err := parseCredentialPayload([]byte(validCredentialPayload+"bplist00\x00\x01"), "keychain")
	if err == nil || !strings.Contains(err.Error(), "unreadable credential") {
		t.Fatalf("a payload with trailing bytes: %v", err)
	}
}

// The payload holds an access token, and trailing bytes can be the tail of a
// previous token, so no part of it may reach a log line.
func TestParseCredentialPayloadNeverEchoesTheBlob(t *testing.T) {
	secrets := []string{"sk-ant-oat-secret", "sk-ant-ort-secret"}
	bodies := [][]byte{
		[]byte(validCredentialPayload + `xToken":"sk-ant-ort-leftover"}}`),
		[]byte(validCredentialPayload + "bplist00"),
		[]byte(validCredentialPayload + "\x00\x00\x00"),
		[]byte(validCredentialPayload + " trailing text"),
		append([]byte(validCredentialPayload), 0xff, 0xfe),
	}
	for _, body := range bodies {
		_, err := parseCredentialPayload(body, "keychain")
		if err == nil {
			t.Fatalf("payload %q should not decode", trimForName(body))
		}
		message := err.Error()
		for _, secret := range secrets {
			if strings.Contains(message, secret) {
				t.Fatalf("decode error leaked a secret: %q", message)
			}
		}
		if strings.Contains(message, "leftover") {
			t.Fatalf("decode error leaked trailing payload bytes: %q", message)
		}
	}
}

func trimForName(body []byte) string {
	if len(body) > 32 {
		return string(body[:32]) + "..."
	}
	return string(body)
}
