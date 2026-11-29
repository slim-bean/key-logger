package loki_test

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/grafana/loki-client-go/pkg/metric"
	"github.com/jpillora/backoff"
	"github.com/mwitkow/go-conntrack"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
)

// Exercise the real Loki configuration decoder and histogram, not a parallel
// test-only decoder. Arrays are a valid config input but previously panicked.
func TestHistogramArrayBuckets(t *testing.T) {
	h, err := metric.NewHistograms("dependency_bucket_test", "synthetic observations", map[string]interface{}{
		"buckets": [3]float64{0.1, 0.5, 1}, "value": "duration",
	}, 60)
	if err != nil {
		t.Fatal(err)
	}
	if h.Cfg.Value == nil || *h.Cfg.Value != "duration" {
		t.Fatalf("lost value selector: %+v", h.Cfg)
	}
	labels := model.LabelSet{"job": "synthetic"}
	histogram := h.With(labels)
	for _, v := range []float64{0.05, 0.2, 0.8, 2} {
		histogram.Observe(v)
	}
	var got dto.Metric
	if err := histogram.Write(&got); err != nil {
		t.Fatal(err)
	}
	if got.Histogram.GetSampleCount() != 4 || got.Histogram.GetSampleSum() != 3.05 {
		t.Fatalf("unexpected samples: %v", &got)
	}
	if len(got.Histogram.Bucket) != 3 {
		t.Fatalf("unexpected buckets: %v", &got)
	}
	for i, bucket := range got.Histogram.Bucket {
		if bucket.GetUpperBound() != h.Cfg.Buckets[i] || bucket.GetCumulativeCount() != uint64(i+1) {
			t.Fatalf("unexpected bucket %d: %v", i, bucket)
		}
	}
	// Serialization must retain the selector and finite bucket configuration.
	data, err := json.Marshal(h.Cfg)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip metric.HistogramConfig
	if err := json.Unmarshal(data, &roundtrip); err != nil || len(roundtrip.Buckets) != 3 {
		t.Fatalf("configuration roundtrip: %s, %v", data, err)
	}
}

type temporaryAcceptError struct{}

func (temporaryAcceptError) Error() string   { return "synthetic temporary accept failure" }
func (temporaryAcceptError) Temporary() bool { return true }

type scriptedListener struct {
	net.Listener
	calls int
	conn  net.Conn
	err   error
}

func (s *scriptedListener) Accept() (net.Conn, error) {
	s.calls++
	if s.calls <= 2 {
		return nil, temporaryAcceptError{}
	}
	return s.conn, s.err
}

func TestTrackedListenerRetriesTemporaryAccept(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	inner := &scriptedListener{conn: server}
	listener := conntrack.NewListener(inner, conntrack.TrackWithoutMonitoring(), conntrack.TrackWithRetries(backoff.Backoff{
		Min: time.Nanosecond, Max: time.Nanosecond, Factor: 2,
	}))
	conn, err := listener.Accept()
	if err != nil || inner.calls != 3 {
		t.Fatalf("retry result: conn=%v calls=%d err=%v", conn, inner.calls, err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := client.Write([]byte("synthetic")); done <- err }()
	defer func() { client.Close(); <-done }()
	buf := make([]byte, 9)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "synthetic" {
		t.Fatalf("wrapped connection payload=%q err=%v", buf, err)
	}
	// A permanent error must escape, not become an unbounded retry loop.
	permanent := errors.New("synthetic closed listener")
	inner = &scriptedListener{calls: 2, err: permanent}
	listener = conntrack.NewListener(inner, conntrack.TrackWithoutMonitoring(), conntrack.TrackWithRetries(backoff.Backoff{
		Min: time.Nanosecond, Max: time.Nanosecond,
	}))
	if _, err := listener.Accept(); !errors.Is(err, permanent) || inner.calls != 3 {
		t.Fatalf("permanent error was retried or lost: calls=%d err=%v", inner.calls, err)
	}
}
