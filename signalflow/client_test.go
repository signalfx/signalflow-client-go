// Copyright Splunk Inc.
// SPDX-License-Identifier: Apache-2.0

package signalflow

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/signalfx/signalflow-client-go/v2/signalflow/messages"
	"github.com/signalfx/signalfx-go/idtool"
	"github.com/stretchr/testify/require"
)

func TestAuthenticationFlow(t *testing.T) {
	t.Parallel()
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)
	defer c.Close()

	comp, err := c.Execute(context.Background(), &ExecuteRequest{
		Program: "data('cpu.utilization').publish()",
	})
	require.Nil(t, err)

	resolution, _ := comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	require.Equal(t, []map[string]interface{}{
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-1",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
	}, fakeBackend.received)
}

func TestUnknownChannelMessageDoesNotDeadlock(t *testing.T) {
	t.Parallel()

	c := &Client{channelsByName: make(map[string]chan messages.Message)}
	err := c.handleMessage(
		[]byte(`{"type":"control-message","channel":"missing","event":"STREAM_START"}`),
		websocket.TextMessage,
	)
	require.NoError(t, err)

	registered := make(chan struct{})
	go func() {
		c.registerChannel("registered-after-unknown-message")
		close(registered)
	}()

	select {
	case <-registered:
	case <-time.After(time.Second):
		t.Fatal("client mutex remained locked after handling an unknown channel")
	}
}

func TestTerminalChannelMessagesUnregisterChannel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		message   string
		wantError bool
	}{
		{
			name:    "end of channel",
			message: `{"type":"control-message","channel":"ch-1","event":"END_OF_CHANNEL"}`,
		},
		{
			name:    "channel abort",
			message: `{"type":"control-message","channel":"ch-1","event":"CHANNEL_ABORT"}`,
		},
		{
			name:      "channel error",
			message:   `{"type":"error","channel":"ch-1","error":400,"message":"bad program"}`,
			wantError: true,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			c := &Client{channelsByName: make(map[string]chan messages.Message)}
			channel := c.registerChannel("ch-1")
			comp := newComputation(channel, "ch-1", c)

			require.NoError(t, c.handleMessage([]byte(test.message), websocket.TextMessage))

			select {
			case _, ok := <-channel:
				require.False(t, ok, "expected the computation's message channel to be closed")
			default:
				t.Fatal("computation's message channel is still open")
			}

			drainChannel(comp.Data())
			if test.wantError {
				require.Error(t, comp.Err())
			} else {
				require.NoError(t, comp.Err())
			}

			c.Lock()
			require.NotContains(t, c.channelsByName, "ch-1")
			c.Unlock()
		})
	}
}

func TestNonTerminalChannelMessageRemainsRegistered(t *testing.T) {
	t.Parallel()

	c := &Client{channelsByName: make(map[string]chan messages.Message)}
	channel := c.registerChannel("ch-1")

	handled := make(chan error, 1)
	go func() {
		handled <- c.handleMessage(
			[]byte(`{"type":"control-message","channel":"ch-1","event":"STREAM_START"}`),
			websocket.TextMessage,
		)
	}()

	message := <-channel
	require.IsType(t, &messages.BaseControlMessage{}, message)
	require.NoError(t, <-handled)

	c.Lock()
	require.Equal(t, channel, c.channelsByName["ch-1"])
	c.Unlock()

	c.unregisterChannel("ch-1", channel)
}

func TestChannelErrorDoesNotBlockNextComputation(t *testing.T) {
	t.Parallel()

	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	connections := make(chan *websocket.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		select {
		case connections <- conn:
		case <-ctx.Done():
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)

	c, err := NewClient(StreamURL("ws" + strings.TrimPrefix(server.URL, "http")))
	require.NoError(t, err)
	t.Cleanup(c.Close)

	var conn *websocket.Conn
	select {
	case conn = <-connections:
	case <-ctx.Done():
		t.Fatal("test backend did not receive a WebSocket connection")
	}
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(deadline))
	require.NoError(t, conn.SetWriteDeadline(deadline))

	readRequest := func(wantType, wantChannel string) {
		t.Helper()
		var request struct {
			Type    string `json:"type"`
			Channel string `json:"channel"`
		}
		require.NoError(t, conn.ReadJSON(&request))
		require.Equal(t, wantType, request.Type)
		require.Equal(t, wantChannel, request.Channel)
	}
	readRequest("authenticate", "")
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"authenticated"}`)))

	first, err := c.Execute(ctx, &ExecuteRequest{Program: "bad program"})
	require.NoError(t, err)
	readRequest("execute", "ch-1")
	second, err := c.Execute(ctx, &ExecuteRequest{Program: "data('cpu.utilization').publish()"})
	require.NoError(t, err)
	readRequest("execute", "ch-2")

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","channel":"ch-1","error":400,"message":"bad program"}`)))
	select {
	case _, ok := <-first.Data():
		require.False(t, ok, "expected the failed computation's data channel to be closed")
	case <-ctx.Done():
		t.Fatal("first computation did not finish after the channel error")
	}
	var computationErr *ComputationError
	require.ErrorAs(t, first.Err(), &computationErr)
	require.Equal(t, &ComputationError{Code: 400, Message: "bad program"}, computationErr)

	// Unblock the old client's reader during teardown if the late message stalls it.
	t.Cleanup(func() { go drainChannel(first.channel) })
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"control-message","channel":"ch-1","event":"END_OF_CHANNEL"}`)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"control-message","channel":"ch-2","event":"JOB_START","handle":"second-handle"}`)))

	handle, err := second.Handle(ctx)
	require.NoError(t, err, "the first computation's late message must not block the second")
	require.Equal(t, "second-handle", handle)
}

func TestCompletedComputationsDoNotAccumulateRegisteredChannels(t *testing.T) {
	t.Parallel()

	c := &Client{channelsByName: make(map[string]chan messages.Message)}
	for i := 0; i < 100; i++ {
		channelName := fmt.Sprintf("ch-%d", i)
		channel := c.registerChannel(channelName)
		comp := newComputation(channel, channelName, c)
		message := fmt.Sprintf(
			`{"type":"control-message","channel":%q,"event":"END_OF_CHANNEL"}`,
			channelName,
		)

		require.NoError(t, c.handleMessage([]byte(message), websocket.TextMessage))
		drainChannel(comp.Data())
	}

	c.Lock()
	require.Empty(t, c.channelsByName)
	c.Unlock()
}

func TestTerminalMessageAndChannelCloseDoNotRace(t *testing.T) {
	t.Parallel()

	for i := 0; i < 100; i++ {
		c := &Client{channelsByName: make(map[string]chan messages.Message)}
		channel := c.registerChannel("ch-1")

		handled := make(chan error, 1)
		go func() {
			handled <- c.handleMessage(
				[]byte(`{"type":"control-message","channel":"ch-1","event":"END_OF_CHANNEL"}`),
				websocket.TextMessage,
			)
		}()
		closed := make(chan struct{})
		go func() {
			c.closeRegisteredChannels()
			close(closed)
		}()

		drainChannel(channel)
		require.NoError(t, <-handled)
		<-closed

		c.Lock()
		require.Empty(t, c.channelsByName)
		c.Unlock()
	}
}

func drainChannel[T any](channel <-chan T) {
	for {
		if _, ok := <-channel; !ok {
			return
		}
	}
}

func TestBasicComputation(t *testing.T) {
	t.Parallel()
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)
	defer c.Close()

	tsids := []idtool.ID{idtool.ID(rand.Int63()), idtool.ID(rand.Int63())}
	for i, host := range []string{"host1", "host2"} {
		fakeBackend.AddTSIDMetadata(tsids[i], &messages.MetadataProperties{
			Metric: "jobs_queued",
			CustomProperties: map[string]string{
				"host": host,
			},
		})
	}

	for i, val := range []float64{5, 10} {
		fakeBackend.SetTSIDFloatData(tsids[i], val)
	}

	program := "data('cpu.utilization').publish()"
	fakeBackend.AddProgramTSIDs(program, tsids)

	comp, err := c.Execute(context.Background(), &ExecuteRequest{
		Program:    program,
		Resolution: 1 * time.Second,
	})
	require.Nil(t, err)

	resolution, _ := comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	dataMsg := <-comp.Data()
	require.Len(t, dataMsg.Payloads, 2)
	require.Equal(t, dataMsg.Payloads[0].Float64(), float64(5))
	require.Equal(t, dataMsg.Payloads[1].Float64(), float64(10))
}

func TestMultipleComputations(t *testing.T) {
	t.Parallel()
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)
	defer c.Close()

	for i := 1; i < 50; i++ {
		comp, err := c.Execute(context.Background(), &ExecuteRequest{
			Program:    "data('cpu.utilization').publish()",
			Resolution: time.Duration(i) * time.Second,
		})
		require.Nil(t, err)

		resolution, _ := comp.Resolution(context.Background())
		require.Equal(t, time.Duration(i)*time.Second, resolution)
		require.Equal(t, fmt.Sprintf("ch-%d", i), comp.name)
	}
}

func TestShutdown(t *testing.T) {
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)

	var comps []*Computation
	for i := 1; i < 3; i++ {
		comp, err := c.Execute(context.Background(), &ExecuteRequest{
			Program:    "data('cpu.utilization').publish()",
			Resolution: time.Duration(i) * time.Second,
		})
		require.Nil(t, err)
		comps = append(comps, comp)

		resolution, _ := comp.Resolution(context.Background())
		require.Equal(t, time.Duration(i)*time.Second, resolution)
		require.Equal(t, fmt.Sprintf("ch-%d", i), comp.name)
	}

	c.Close()

	for _, comp := range comps {
		_, ok := <-comp.Data()
		require.False(t, ok)
	}
}

func TestReconnect(t *testing.T) {
	t.Parallel()
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)
	defer c.Close()

	comp, err := c.Execute(context.Background(), &ExecuteRequest{
		Program: "data('cpu.utilization').publish()",
	})
	require.Nil(t, err)

	resolution, _ := comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	require.Equal(t, []map[string]interface{}{
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-1",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
	}, fakeBackend.received)

	fakeBackend.KillExistingConnections()

	for {
		_, ok := <-comp.Data()
		if !ok {
			break
		}
	}

	comp, err = c.Execute(context.Background(), &ExecuteRequest{
		Program: "data('cpu.utilization').publish()",
	})
	require.Nil(t, err)

	resolution, _ = comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	t.Log(fakeBackend.received)
	require.Equal(t, []map[string]interface{}{
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-1",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-2",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
	}, fakeBackend.received)
}

func TestReconnectAfterBackendDown(t *testing.T) {
	t.Parallel()
	fakeBackend := NewRunningFakeBackend()
	defer fakeBackend.Stop()

	c, err := NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
	require.Nil(t, err)

	defer c.Close()

	comp, err := c.Execute(context.Background(), &ExecuteRequest{
		Program: "data('cpu.utilization').publish()",
	})
	require.Nil(t, err)

	resolution, _ := comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	require.Equal(t, []map[string]interface{}{
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-1",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
	}, fakeBackend.received)

	fakeBackend.Stop()
	for {
		_, ok := <-comp.Data()
		if !ok {
			break
		}
	}

	time.Sleep(7 * time.Second)
	fakeBackend.Restart()

	comp, err = c.Execute(context.Background(), &ExecuteRequest{
		Program: "data('cpu.utilization').publish()",
	})
	require.Nil(t, err)

	resolution, _ = comp.Resolution(context.Background())
	require.Equal(t, 1*time.Second, resolution)

	require.Equal(t, []map[string]interface{}{
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-1",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
		{
			"type":  "authenticate",
			"token": fakeBackend.AccessToken,
		},
		{
			"type":       "execute",
			"channel":    "ch-2",
			"immediate":  false,
			"maxDelay":   0.,
			"program":    "data('cpu.utilization').publish()",
			"resolution": 0.,
			"start":      0.,
			"stop":       0.,
			"timezone":   "",
		},
	}, fakeBackend.received)
}

func TestFailedConnGoroutineShutdown(t *testing.T) {
	fakeBackend := NewRunningFakeBackend()
	fakeBackend.Stop()

	startingGoroutines := runtime.NumGoroutine()
	clients := make([]*Client, 100)
	var wg sync.WaitGroup
	for i := range clients {
		var err error
		clients[i], err = NewClient(StreamURL(fakeBackend.URL()), AccessToken(fakeBackend.AccessToken))
		require.Nil(t, err)

		wg.Add(1)
		go func(c *Client) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err = c.Execute(ctx, &ExecuteRequest{
				Program: "data('cpu.utilization').publish()",
			})
			cancel()
			t.Logf("execute error: %v", err)
			require.Error(t, err)
			wg.Done()
		}(clients[i])
	}
	wg.Wait()

	for _, c := range clients {
		c.Close()
	}
	time.Sleep(1 * time.Second)

	require.InDelta(t, startingGoroutines, runtime.NumGoroutine(), 10)
}
