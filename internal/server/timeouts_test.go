package server

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

const (
	// connectionHoldLimit is the longest a silent client may keep a connection.
	connectionHoldLimit = 5 * time.Minute
	// slowOperation is longer than every connection timeout.
	slowOperation = time.Hour
	slowAnswer    = "slow answer"
)

// pipeListener serves in-memory connections, so deadlines follow the fake clock of a synctest bubble.
type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.closed)

	return nil
}

func (*pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	l.connections <- server

	return client, nil
}

// startProductionServer runs the server with the same configuration as Run.
func startProductionServer(t *testing.T) *pipeListener {
	t.Helper()

	s := NewServer(nil, nil, nil)
	s.InitV2Api()
	s.router.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(slowOperation)

		_, _ = io.WriteString(w, slowAnswer) //nolint:errcheck // The client checks the received body.
	})

	listener := &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	httpServer := s.httpServer()
	stopped := make(chan error, 1)

	go func() { stopped <- httpServer.Serve(listener) }()

	t.Cleanup(func() {
		require.NoError(t, httpServer.Close())
		require.ErrorIs(t, <-stopped, http.ErrServerClosed)
	})

	return listener
}

// requireClosedByServer waits for the server to hang up on a client that sends nothing more.
func requireClosedByServer(t *testing.T, connection net.Conn, reader io.Reader) {
	t.Helper()

	require.NoError(t, connection.SetReadDeadline(time.Now().Add(connectionHoldLimit)))

	_, err := io.Copy(io.Discard, reader)
	require.NoError(t, err, "the server must close the connection before the client gives up")
}

func TestConnectionWithUnfinishedHeadersIsClosed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		connection, err := startProductionServer(t).dial(t.Context(), "", "")
		require.NoError(t, err)

		defer connection.Close() //nolint:errcheck // The server has already closed its end.

		_, err = io.WriteString(connection, "GET /health HTTP/1.1\r\nHost: tea.example\r\nX-Slow: ")
		require.NoError(t, err)

		requireClosedByServer(t, connection, connection)
	})
}

func TestIdleKeepAliveConnectionIsClosed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		connection, err := startProductionServer(t).dial(t.Context(), "", "")
		require.NoError(t, err)

		defer connection.Close() //nolint:errcheck // The server has already closed its end.

		_, err = io.WriteString(connection, "GET /health HTTP/1.1\r\nHost: tea.example\r\n\r\n")
		require.NoError(t, err)

		reader := bufio.NewReader(connection)
		response, err := http.ReadResponse(reader, nil)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.False(t, response.Close, "the connection must stay reusable after a response")

		requireClosedByServer(t, connection, reader)
	})
}

func TestSlowAnswerIsDelivered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		transport := &http.Transport{DialContext: startProductionServer(t).dial}
		defer transport.CloseIdleConnections()

		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://tea.example/slow", nil)
		require.NoError(t, err)

		response, err := transport.RoundTrip(request)
		require.NoError(t, err)

		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, slowAnswer, string(body))
	})
}

func TestSlowUploadIsAccepted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		transport := &http.Transport{DialContext: startProductionServer(t).dial}
		defer transport.CloseIdleConnections()

		body, upload := io.Pipe()
		defer body.Close() //nolint:errcheck // A pipe reader never fails to close.

		go func() {
			for _, part := range []string{`{"query":"query `, `{ __typename }"}`} {
				time.Sleep(slowOperation)

				_, _ = io.WriteString(upload, part) //nolint:errcheck // The server's answer proves delivery.
			}

			_ = upload.Close() //nolint:errcheck // A pipe writer never fails to close.
		}()

		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tea.example"+v2QueryPath, body)
		require.NoError(t, err)
		request.Header.Set(responseContentTypeHeader, apiContentType)

		response, err := transport.RoundTrip(request)
		require.NoError(t, err)

		answer, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Contains(t, string(answer), `"__typename":"Query"`)
	})
}

func TestQuietWebsocketStaysOpen(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		transport := &http.Transport{DialContext: startProductionServer(t).dial}
		defer transport.CloseIdleConnections()

		connection, response, err := websocket.Dial(t.Context(), "ws://tea.example"+v2QueryPath, &websocket.DialOptions{
			HTTPClient:   &http.Client{Transport: transport},
			Subprotocols: []string{websocketProtocol},
		})
		if response != nil && response.Body != nil {
			require.NoError(t, response.Body.Close())
		}

		require.NoError(t, err)

		defer connection.CloseNow() //nolint:errcheck // The test is over; the close result does not matter.

		var message struct {
			Type string `json:"type"`
		}

		require.NoError(t, wsjson.Write(t.Context(), connection, map[string]string{"type": websocketInitMessage}))
		require.NoError(t, wsjson.Read(t.Context(), connection, &message))
		require.Equal(t, websocketAcknowledgedType, message.Type)

		time.Sleep(slowOperation)

		require.NoError(t, connection.Write(t.Context(), websocket.MessageText,
			[]byte(`{"id":"late","type":"subscribe","payload":{"query":"query { __typename }"}}`)))

		_, reply, err := connection.Read(t.Context())
		require.NoError(t, err)
		require.Contains(t, string(reply), `"type":"next"`)
	})
}
