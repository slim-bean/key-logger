package loki_test

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/common/config"
	"key-logger/pkg/loki/loghttp"
)

// Cover the real Prometheus transport factory used by the Loki dependency.
// Push explicitly disables HTTP2; the enabled case exercises the optional
// transport integration, not proof of HTTP2 push or native capture behavior.
func TestConfiguredTransportUnicodeHostnameAndProtocol(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("http2=%t", enabled), func(t *testing.T) {
			wantProtocol := 1
			if enabled {
				wantProtocol = 2
			}
			var requests atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.ProtoMajor != wantProtocol || r.Method != http.MethodGet || r.URL.Path != "/loki/api/v1/query_range" || r.URL.Query().Get("query") != `{job="synthetic"}` || r.Header.Get("X-Synthetic") != "transport" {
					t.Errorf("unexpected request: protocol=%s method=%s url=%s headers=%v", r.Proto, r.Method, r.URL, r.Header)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"job":"synthetic"},"values":[["1700000000000000000","fixture"]]}]}}`)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()

			ca := filepath.Join(t.TempDir(), "fixture-ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := config.DefaultHTTPClientConfig
			// Trust only the synthetic server certificate; do not disable verification.
			cfg.TLSConfig = config.TLSConfig{CAFile: ca, ServerName: server.Certificate().DNSNames[0]}
			opts := []config.HTTPClientOption{config.WithDialContextFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
				// Unicode hostnames must be converted before dialing, never resolved
				// through public DNS. Every connection goes to the loopback fixture.
				if address != "xn--bcher-kva.example:443" {
					return nil, fmt.Errorf("unexpected dial address %q", address)
				}
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, server.Listener.Addr().String())
			})}
			if !enabled {
				opts = append(opts, config.WithHTTP2Disabled())
			}
			client, err := config.NewClientFromConfig(cfg, "synthetic-loki", opts...)
			if err != nil {
				t.Fatal(err)
			}
			client.Timeout = 5 * time.Second
			defer client.CloseIdleConnections()
			for i := 0; i < 2; i++ {
				req, err := http.NewRequest(http.MethodGet, "https://bücher.example/loki/api/v1/query_range?query=%7Bjob%3D%22synthetic%22%7D", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Synthetic", "transport")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				data, readErr := io.ReadAll(resp.Body)
				resp.Body.Close()
				if readErr != nil || resp.StatusCode != http.StatusOK || resp.ProtoMajor != wantProtocol {
					t.Fatalf("response: status=%d protocol=%s err=%v body=%s", resp.StatusCode, resp.Proto, readErr, data)
				}
				var response loghttp.QueryResponse
				if err := response.UnmarshalJSON(data); err != nil {
					t.Fatal(err)
				}
				streams, ok := response.Data.Result.(loghttp.Streams)
				if response.Status != loghttp.QueryStatusSuccess || !ok || len(streams) != 1 || streams[0].Labels["job"] != "synthetic" || len(streams[0].Entries) != 1 || streams[0].Entries[0].Line != "fixture" {
					t.Fatalf("unexpected decoded Loki result: %+v", response)
				}
			}
			if requests.Load() != 2 {
				t.Fatalf("requests=%d, want 2", requests.Load())
			}
		})
	}
}
