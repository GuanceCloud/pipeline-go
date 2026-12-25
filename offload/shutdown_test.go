package offload

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/require"
)

func TestStopReleasesSendersAndDrains(t *testing.T) {
	sender := &sender4test{}
	w := &OffloadWorker{ch: newDataChan(), stopChan: make(chan struct{}), sender: sender}
	batch := make([]*point.Point, ptsBuf+3)
	for range chanSize {
		require.NoError(t, w.Send(point.Logging, batch))
	}
	done := make(chan error, 1)
	go func() { done <- w.Send(point.Logging, batch) }()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(w.Stop)
	}
	wg.Wait()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("sender blocked after Stop")
	}
	require.NoError(t, w.Customer(t.Context(), point.Logging))
	require.Len(t, sender.d, chanSize*len(batch))
	require.Error(t, w.Send(point.Logging, batch))
	require.Empty(t, w.ch.logging)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackedBody struct {
	*strings.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

func TestReceiverRetriesAndClosesBodies(t *testing.T) {
	data := []*point.Point{point.NewPoint("test", point.NewKVs(map[string]any{"n": 1}), point.CommonLoggingOptions()...)}
	empty, err := NewDKRecver(nil)
	require.NoError(t, err)
	require.ErrorContains(t, empty.Send(0, point.Logging, data), "no server address")

	receiver, err := NewDKRecver([]string{"http://example.test"})
	require.NoError(t, err)
	require.Positive(t, receiver.httpCli.Timeout)
	var bodies []*trackedBody
	var requests []string
	receiver.httpCli.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		requests = append(requests, string(payload))
		status := []int{503, 200, 400}[len(bodies)]
		body := &trackedBody{Reader: strings.NewReader("response")}
		bodies = append(bodies, body)
		return &http.Response{StatusCode: status, Body: body}, nil
	})
	require.NoError(t, receiver.Send(0, point.Logging, data))
	require.Len(t, requests, 2)
	require.NotEmpty(t, requests[0])
	require.Equal(t, requests[0], requests[1])
	require.EqualError(t, receiver.Send(0, point.Logging, data), "lastErrPostURL, http status code: 400, body: response")
	for _, b := range bodies {
		require.True(t, b.closed)
		require.Zero(t, b.Len())
	}
}
