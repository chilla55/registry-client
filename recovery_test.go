package registryclient

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRetryDelayBounds(t *testing.T) {
	for i := 1; i <= 20; i++ {
		d := retryDelay(i)
		if d < 500*time.Millisecond || d > maxRetryDelay {
			t.Fatalf("attempt %d: %s", i, d)
		}
	}
}

func TestCloseCancelsDialRetry(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c := newMockClient(addr, "test", "test", 8080, nil, false)
	retry := make(chan struct{}, 1)
	c.On(EventRetrying, func(Event) {
		select {
		case retry <- struct{}{}:
		default:
		}
	})
	result := make(chan error, 1)
	go func() { _, err := c.dialWithRetry(addr, 1); result <- err }()
	select {
	case <-retry:
	case <-time.After(3 * time.Second):
		t.Fatal("no retry")
	}
	c.Close()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("expected cancelled dial")
		}
	case <-time.After(time.Second):
		t.Fatal("dial retry did not stop")
	}
}

func TestConcurrentWireCommands(t *testing.T) {
	m, err := NewMockRegistry(t)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c := newMockClient(m.GetAddress(), "test", "test", 8080, nil, false)
	if err := c.InitWithCleanup(false); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := c.Ping(); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			v, err := c.SessionInfo()
			if err != nil || v["session_id"] != "test-session-123" {
				t.Errorf("session reply: %v %v", v, err)
			}
		}()
	}
	wg.Wait()
}

func TestAutomaticRecoveryAfterSocketClose(t *testing.T) {
	m, err := NewMockRegistry(t)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c := newMockClient(m.GetAddress(), "test", "test", 8080, nil, false)
	if err := c.InitWithCleanup(false); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	done := make(chan struct{})
	go func() { c.StartKeepalive(); close(done) }()
	defer func() { c.Close(); <-done }()
	recovered := make(chan struct{}, 1)
	c.On(EventReconnected, func(Event) {
		select {
		case recovered <- struct{}{}:
		default:
		}
	})
	m.mu.Lock()
	for _, conn := range m.connections {
		conn.Close()
	}
	m.mu.Unlock()
	select {
	case <-recovered:
	case <-time.After(12 * time.Second):
		t.Fatal("did not reconnect within 12s")
	}
	if err := c.Ping(); err != nil {
		t.Fatal(err)
	}
}

// The registry restart loses its session and assigns fresh route IDs.
func TestReregisterReplaysCorrectHealthChecks(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	type entry struct{ session, route, path string }
	checks := make(chan entry, 10)
	var wg sync.WaitGroup
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for n := 1; ; n++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(n int, conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				scanner := bufio.NewScanner(conn)
				route := 0
				for scanner.Scan() {
					parts := strings.Split(scanner.Text(), "|")
					reply := "OK"
					switch parts[0] {
					case "REGISTER":
						reply = fmt.Sprintf("ACK|session-%d", n)
					case "RECONNECT":
						if n == 2 {
							reply = "ERROR|no session"
						} else {
							reply = "REREGISTER"
						}
					case "ROUTE_ADD":
						route++
						reply = fmt.Sprintf("ROUTE_OK|route-%d-%d", n, route)
					case "HEALTH_SET":
						checks <- entry{parts[1], parts[2], parts[3]}
						reply = "HEALTH_OK"
					case "MAINT_ENTER":
						reply = "ACK\nMAINT_OK|ALL"
					case "PING":
						reply = "PONG"
					}
					if _, err := fmt.Fprintln(conn, reply); err != nil {
						return
					}
				}
			}(n, conn)
		}
	}()
	c := newMockClient(listener.Addr().String(), "test", "test", 8080, nil, false)
	defer func() { c.Close(); listener.Close(); <-stopped; wg.Wait() }()
	if err := c.InitWithCleanup(false); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/a", "/b"} {
		id, err := c.AddRoute([]string{"example.com"}, path, "http://10.251.1.1:80", 10)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.SetHealthCheck(id, fmt.Sprintf("/check%d", i), "30s", "5s"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetOptions("compression", "true"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyConfig(); err != nil {
		t.Fatal(err)
	}
	if err := c.MaintenanceEnterAll(); err != nil {
		t.Fatal(err)
	}
	<-checks
	<-checks
	// Repeat to check that mappings survive more than one re-registration.
	for n := 2; n <= 3; n++ {
		if err := c.reconnect(); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for i := 0; i < 2; i++ {
			select {
			case e := <-checks:
				got[e.route] = e.path
			case <-time.After(time.Second):
				t.Fatal("missing replay")
			}
		}
		for i := 0; i < 2; i++ {
			if got[fmt.Sprintf("route-%d-%d", n, i+1)] != fmt.Sprintf("/check%d", i) {
				t.Fatalf("incorrect health mapping: %v", got)
			}
		}
		if !c.IsInMaintenanceMode() {
			t.Fatal("maintenance lost")
		}
	}
}

func TestPingTimeoutInvalidatesConnection(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c := newMockClient("unused", "test", "test", 8080, nil, false)
	c.conn = client
	c.scanner = bufio.NewScanner(client)
	c.sessionID = "test"
	defer c.Close()
	read := make(chan struct{})
	go func() { s := bufio.NewScanner(server); s.Scan(); close(read) }()
	started := time.Now()
	if err := c.Ping(); err == nil {
		t.Fatal("expected timeout")
	}
	<-read
	if elapsed := time.Since(started); elapsed > pingTimeout+2*time.Second {
		t.Fatalf("ping blocked %s", elapsed)
	}
	if c.conn != nil || c.scanner != nil {
		t.Fatal("timed out stream was not invalidated")
	}
}

func TestReplayFailurePreservesMapping(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c := newMockClient("unused", "test", "test", 8080, nil, false)
	c.conn = client
	c.scanner = bufio.NewScanner(client)
	c.sessionID = "new"
	defer c.Close()
	route := RouteConfig{Domains: []string{"example.com"}, Path: "/", BackendURL: "http://10.251.1.1:80", Priority: 10}
	key := fmt.Sprintf("%v|%s|%s", route.Domains, route.Path, route.BackendURL)
	c.storedRoutes = []RouteConfig{route}
	c.routeIDs[key] = "old-id"
	c.storedHealthChecks["old-id"] = HealthCheckConfig{RouteID: "old-id", Path: "/alive", Interval: "30s", Timeout: "5s"}
	go func() {
		sc := bufio.NewScanner(server)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "ROUTE_ADD|") {
				fmt.Fprintln(server, "ROUTE_OK|new-id")
			} else {
				fmt.Fprintln(server, "ERROR|rejected")
				return
			}
		}
	}()
	_ = client.SetDeadline(time.Now().Add(time.Second))
	if err := c.replayConfiguration(); err == nil {
		t.Fatal("expected replay failure")
	}
	if c.routeIDs[key] != "old-id" || c.storedHealthChecks["old-id"].Path != "/alive" {
		t.Fatal("old configuration lost on failed replay")
	}
}
