package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"
)

type testListener struct {
	net.Listener
}

func TestNewHTTPServerSetsDefensiveTimeouts(t *testing.T) {
	server := newHTTPServer(":0", http.NewServeMux())

	if server.ReadHeaderTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout = %s, want positive timeout", server.ReadHeaderTimeout)
	}
	if server.IdleTimeout <= 0 {
		t.Fatalf("IdleTimeout = %s, want positive timeout", server.IdleTimeout)
	}
	if server.MaxHeaderBytes < 8<<10 {
		t.Fatalf("MaxHeaderBytes = %d, want at least 8KiB", server.MaxHeaderBytes)
	}
	if server.ReadTimeout != 0 {
		t.Fatalf("ReadTimeout = %s, want zero so upgraded WebSocket connections are not capped", server.ReadTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %s, want zero so upgraded WebSocket connections are not capped", server.WriteTimeout)
	}
	if server.IdleTimeout < time.Minute {
		t.Fatalf("IdleTimeout = %s, want at least 1m", server.IdleTimeout)
	}
}

func TestDownstreamWebSocketOptionUsesSmallBoundedMessages(t *testing.T) {
	option := downstreamServerOption()
	if option.ReadMaxPayloadSize != downstreamReadMaxPayloadSize {
		t.Fatalf("ReadMaxPayloadSize = %d, want %d", option.ReadMaxPayloadSize, downstreamReadMaxPayloadSize)
	}
	if option.ReadMaxPayloadSize > 4<<10 {
		t.Fatalf("ReadMaxPayloadSize = %d, local protocol only needs small ping messages", option.ReadMaxPayloadSize)
	}
	if option.WriteMaxPayloadSize != maxClientMessageBytes {
		t.Fatalf("WriteMaxPayloadSize = %d, want %d", option.WriteMaxPayloadSize, maxClientMessageBytes)
	}
	if option.HandshakeTimeout <= 0 || !option.CheckUtf8Enabled || option.ParallelEnabled {
		t.Fatalf("unexpected downstream option: %+v", option)
	}
	if !option.PermessageDeflate.Enabled || option.PermessageDeflate.PoolSize != 1 {
		t.Fatalf("unexpected per-connection compression settings: %+v", option.PermessageDeflate)
	}
}

func TestParseConfiguredPort(t *testing.T) {
	tests := []struct {
		value string
		want  int
		ok    bool
	}{
		{value: "1088", want: 1088, ok: true},
		{value: " 65535 ", want: 65535, ok: true},
		{value: "0"},
		{value: "65536"},
		{value: "not-a-port"},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got, err := parseConfiguredPort(tt.value)
			if tt.ok {
				if err != nil || got != tt.want {
					t.Fatalf("parseConfiguredPort(%q) = %d, %v; want %d, nil", tt.value, got, err, tt.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("parseConfiguredPort(%q) unexpectedly succeeded", tt.value)
			}
		})
	}
}

func TestListenOnAvailablePortOnlyRetriesAddressInUse(t *testing.T) {
	var attempts []int
	listener, selected, err := listenOnAvailablePort(1088, func(_ string, address string) (net.Listener, error) {
		port, parseErr := strconv.Atoi(address[1:])
		if parseErr != nil {
			t.Fatalf("parse address %q: %v", address, parseErr)
		}
		attempts = append(attempts, port)
		if port == 1088 {
			return nil, syscall.EADDRINUSE
		}
		return &testListener{}, nil
	})
	if err != nil {
		t.Fatalf("listenOnAvailablePort() error = %v", err)
	}
	if listener == nil || selected != 1089 {
		t.Fatalf("listenOnAvailablePort() = (%v, %d), want non-nil listener and 1089", listener, selected)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts = %v, want [1088 1089]", attempts)
	}
}

func TestListenOnAvailablePortReturnsNonAddressErrorImmediately(t *testing.T) {
	wantErr := errors.New("permission denied")
	attempts := 0
	_, _, err := listenOnAvailablePort(1088, func(_, _ string) (net.Listener, error) {
		attempts++
		return nil, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("listenOnAvailablePort() error = %v, want wrapped %v", err, wantErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestListenOnAvailablePortStopsAtMaximumPort(t *testing.T) {
	attempts := 0
	_, _, err := listenOnAvailablePort(65535, func(_, _ string) (net.Listener, error) {
		attempts++
		return nil, syscall.EADDRINUSE
	})
	if err == nil {
		t.Fatal("listenOnAvailablePort() unexpectedly succeeded")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestNewAppRejectsNilConfig(t *testing.T) {
	if _, err := NewApp(context.Background(), nil, nil); err == nil {
		t.Fatal("NewApp() unexpectedly accepted nil config")
	}
}

func TestNewAppProgrammaticCookieDefaultsAndExplicitOptOut(t *testing.T) {
	base := Config{
		Port: "1088", Cookie: CookieConfig{Douyin: "global-cookie", Rooms: map[string]string{"room": "room-cookie"}},
		Monitor: MonitorConfig{PollInterval: time.Second, NotifyInterval: time.Second}, Sign: SignConfig{Provider: signProviderLocal},
	}
	app, err := NewApp(context.Background(), &base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := app.roomManager.cookieForRoom("room", ""); got != "room-cookie" {
		t.Fatalf("zero-value programmatic config cookie = %q, want room-cookie", got)
	}
	app.roomManager.Close()

	base.Cookie.SetUseStoredCookie(false)
	app, err = NewApp(context.Background(), &base, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.roomManager.Close()
	if got := app.roomManager.cookieForRoom("room", ""); got != "" {
		t.Fatalf("explicit cookie opt-out = %q, want empty", got)
	}
}

func TestBuildHTTPMuxConvertsInvalidPatternPanicToError(t *testing.T) {
	app, err := NewApp(context.Background(), &Config{
		Port:    "1088",
		Monitor: MonitorConfig{PollInterval: time.Second, NotifyInterval: time.Second},
		Sign:    SignConfig{Provider: signProviderLocal},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a programmatic mutation after NewApp validation. Run must still
	// return an error instead of allowing net/http ServeMux to panic.
	app.config.WebSocket.Path = "/live/{broken"
	if mux, err := app.buildHTTPMux(); err == nil || mux != nil {
		t.Fatalf("buildHTTPMux() = (%v, %v), want nil mux and pattern error", mux, err)
	}
}

func TestAppRunAndShutdownGracefully(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve test port: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatalf("release test port: %v", err)
	}

	app, err := NewApp(context.Background(), &Config{
		Port: strconv.Itoa(port),
		Monitor: MonitorConfig{
			PollInterval:   time.Second,
			NotifyInterval: time.Second,
		},
		Sign: SignConfig{Provider: signProviderLocal},
	}, nil)
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- app.Run()
	}()

	select {
	case <-app.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("App.Run() did not become ready")
	}

	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+app.runningPort, 3*time.Second)
	if err != nil {
		t.Fatalf("dial running server: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close probe connection: %v", err)
	}

	if err := app.Shutdown(); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case err := <-runErrCh:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Run() error = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("App.Run() did not exit after Shutdown()")
	}
}
