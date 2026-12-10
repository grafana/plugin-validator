package signature

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// serveKey makes the public key fetch return the public part of entity.
func serveKey(t *testing.T, entity *openpgp.Entity) {
	t.Helper()
	var pub bytes.Buffer
	w, err := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	require.NoError(t, err)
	require.NoError(t, entity.Serialize(w))
	require.NoError(t, w.Close())

	body, err := json.Marshal(map[string]any{"items": []map[string]string{{"public": pub.String()}}})
	require.NoError(t, err)

	orig := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func sign(t *testing.T, entity *openpgp.Entity, plaintext string) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, entity.PrivateKey, nil)
	require.NoError(t, err)
	_, err = w.Write([]byte(plaintext))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return out.Bytes()
}

func TestReadPluginManifest(t *testing.T) {
	entity, err := openpgp.NewEntity("test", "", "test@example.com", nil)
	require.NoError(t, err)
	serveKey(t, entity)

	const manifest = `{"plugin":"my-plugin","version":"1.0.0","files":{"plugin.json":"abc"}}`
	signed := sign(t, entity, manifest)

	t.Run("valid signature", func(t *testing.T) {
		m, err := readPluginManifest(signed)
		require.NoError(t, err)
		require.Equal(t, "my-plugin", m.Plugin)
		require.Equal(t, "abc", m.Files["plugin.json"])
	})

	t.Run("tampered content", func(t *testing.T) {
		tampered := []byte(strings.Replace(string(signed), "1.0.0", "9.9.9", 1))
		_, err := readPluginManifest(tampered)
		require.ErrorContains(t, err, "failed to check signature")
	})

	t.Run("signed by another key", func(t *testing.T) {
		other, err := openpgp.NewEntity("other", "", "other@example.com", nil)
		require.NoError(t, err)
		_, err = readPluginManifest(sign(t, other, manifest))
		require.ErrorContains(t, err, "failed to check signature")
	})

	t.Run("not a clearsigned message", func(t *testing.T) {
		_, err := readPluginManifest([]byte(manifest))
		require.ErrorContains(t, err, "unable to decode manifest")
	})
}
