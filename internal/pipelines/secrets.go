package pipelines

import (
	"errors"
	"fmt"
	"strings"

	"github.com/caioricciuti/ch-ui/internal/crypto"
)

// SecretMask replaces a stored secret in API responses. A client that sends
// it back unchanged keeps the stored value.
const SecretMask = "***"

// encPrefix marks a config value encrypted with the app secret key. Values
// without it are legacy plaintext and are used as is (and encrypted on the
// next save).
const encPrefix = "enc:v1:"

// secretFields are the connector config keys that hold credentials.
var secretFields = map[string]bool{
	"password":          true,
	"sasl_password":     true,
	"secret_key":        true,
	"access_key":        true,
	"connection_string": true,
	"api_key":           true,
	"auth_token":        true,
}

// IsSecretField reports whether a connector config key holds a credential.
func IsSecretField(key string) bool { return secretFields[key] }

// ErrSecretRetargeted is returned when a save keeps a stored secret but
// changes where it is sent. Stored secrets are write-only, and sending one to
// another host would hand it to whoever runs that host.
var ErrSecretRetargeted = errors.New("the server address or its security settings changed; enter the password and keys again")

// ErrEncryptedInput is returned for a secret sent in its stored form.
var ErrEncryptedInput = errors.New("enter the secret itself, not its stored form")

// secretTargetFields are the connector config keys that decide where, and how
// protected, a stored secret is sent.
var secretTargetFields = []string{"brokers", "endpoint", "use_tls", "sasl_mechanism"}

func sameTarget(cfg, prev map[string]interface{}) bool {
	norm := func(v interface{}) string {
		if v == nil || v == false {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	for _, k := range secretTargetFields {
		if norm(cfg[k]) != norm(prev[k]) {
			return false
		}
	}
	return true
}

// EncryptConfigSecrets returns a copy of cfg with every non-empty secret
// field encrypted. A field sent as SecretMask takes its value from prev (the
// stored config of the same node), so masked GET responses round-trip.
// Values already encrypted are kept.
func EncryptConfigSecrets(cfg, prev map[string]interface{}, key string) (map[string]interface{}, error) {
	out := make(map[string]interface{}, len(cfg))
	for k, v := range cfg {
		out[k] = v
	}
	for k := range secretFields {
		s, ok := out[k].(string)
		if !ok {
			continue
		}
		if s == SecretMask {
			old, _ := prev[k].(string)
			if old == SecretMask {
				old = ""
			}
			if old != "" && !sameTarget(cfg, prev) {
				return nil, ErrSecretRetargeted
			}
			s = old
		} else if old, _ := prev[k].(string); strings.HasPrefix(s, encPrefix) && s != old {
			// Only a value this node already stores may come in encrypted:
			// ciphertext copied from elsewhere would be decrypted and sent.
			return nil, fmt.Errorf("%s: %w", k, ErrEncryptedInput)
		}
		if s == "" || strings.HasPrefix(s, encPrefix) {
			out[k] = s
			continue
		}
		enc, err := crypto.Encrypt(s, key)
		if err != nil {
			return nil, fmt.Errorf("encrypt %s: %w", k, err)
		}
		out[k] = encPrefix + enc
	}
	return out, nil
}

// DecryptConfigSecrets returns a copy of cfg with encrypted secret fields
// decrypted. Plaintext (legacy) values pass through unchanged.
func DecryptConfigSecrets(cfg map[string]interface{}, key string) (map[string]interface{}, error) {
	out := make(map[string]interface{}, len(cfg))
	for k, v := range cfg {
		out[k] = v
	}
	for k := range secretFields {
		s, ok := out[k].(string)
		if !ok || !strings.HasPrefix(s, encPrefix) {
			continue
		}
		plain, err := crypto.Decrypt(strings.TrimPrefix(s, encPrefix), key)
		if err != nil {
			return nil, fmt.Errorf("decrypt %s: %w", k, err)
		}
		out[k] = plain
	}
	return out, nil
}

// MaskConfigSecrets returns a copy of cfg with every non-empty secret field
// replaced by SecretMask.
func MaskConfigSecrets(cfg map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(cfg))
	for k, v := range cfg {
		if s, ok := v.(string); ok && secretFields[k] && s != "" {
			out[k] = SecretMask
			continue
		}
		out[k] = v
	}
	return out
}

// hasPlaintextSecret reports whether a stored config holds an unencrypted
// secret.
func hasPlaintextSecret(cfg map[string]interface{}) bool {
	for k := range secretFields {
		if s, ok := cfg[k].(string); ok && s != "" && s != SecretMask && !strings.HasPrefix(s, encPrefix) {
			return true
		}
	}
	return false
}
