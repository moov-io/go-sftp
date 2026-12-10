package go_sftp_test

import (
	"fmt"
	"sync"
	"testing"

	sftp "github.com/moov-io/go-sftp"
	"github.com/stretchr/testify/require"
)

func TestClientConfig_HostKeys(t *testing.T) {
	tests := []struct {
		name string
		cfg  sftp.ClientConfig
		want []string
	}{
		{
			name: "no host keys",
			cfg:  sftp.ClientConfig{},
			want: nil,
		},
		{
			name: "only HostPublicKey",
			cfg: sftp.ClientConfig{
				HostPublicKey: "public-key",
			},
			want: []string{"public-key"},
		},
		{
			name: "only HostPublicKeys",
			cfg: sftp.ClientConfig{
				HostPublicKeys: []string{
					"public-key-1",
					"public-key-2",
				},
			},
			want: []string{"public-key-1", "public-key-2"},
		},
		{
			name: "combined and unique",
			cfg: sftp.ClientConfig{
				HostPublicKey: "public-key",
				HostPublicKeys: []string{
					"public-key",
					"public-key-1",
					"public-key-1",
				},
			},
			want: []string{"public-key", "public-key-1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.HostKeys()
			require.Equal(t, tt.want, got)
		})
	}
}

func TestClientConfig_HostKeysDoesNotMutateSharedSlice(t *testing.T) {
	buf := make([]string, 4)
	buf[0] = "key-a"
	buf[1] = "sentinel"
	shared := buf[:1]
	cfg1 := sftp.ClientConfig{HostPublicKeys: shared, HostPublicKey: "legacy-1"}
	cfg2 := sftp.ClientConfig{HostPublicKeys: shared, HostPublicKey: "legacy-2"}

	require.Equal(t, []string{"key-a", "legacy-1"}, cfg1.HostKeys())
	require.Equal(t, []string{"key-a", "legacy-2"}, cfg2.HostKeys())
	require.Equal(t, []string{"key-a"}, shared)
	require.Equal(t, "sentinel", shared[:2][1])
}

func TestClientConfig_HostKeysConcurrent(t *testing.T) {
	buf := make([]string, 8)
	buf[0] = "base"
	buf[1] = "sentinel"
	shared := buf[:1]
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cfg := sftp.ClientConfig{HostPublicKeys: shared, HostPublicKey: fmt.Sprintf("k%d", i)}
			_ = cfg.HostKeys()
		}(i)
	}
	wg.Wait()
	require.Equal(t, []string{"base"}, shared)
	require.Equal(t, "sentinel", shared[:2][1])
}
