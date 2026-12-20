package registryclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"
)

// EventType represents different registry events
type EventType string

const (
	// Connection events
	EventConnected     EventType = "CONNECTED"
	EventDisconnected  EventType = "DISCONNECTED"
	EventRetrying      EventType = "RETRYING"
	EventExtendedRetry EventType = "EXTENDED_RETRY"
	EventReconnected   EventType = "RECONNECTED"

	// Route management events
	EventRouteAdded     EventType = "ROUTE_ADDED"
	EventRouteRemoved   EventType = "ROUTE_REMOVED"
	EventHealthCheckSet EventType = "HEALTH_CHECK_SET"
	EventConfigApplied  EventType = "CONFIG_APPLIED"

	// Maintenance mode events (simplified - main doesn't need to know proxy vs local)
	EventMaintenanceEntered EventType = "MAINT_ENTERED" // Maintenance mode active
	EventMaintenanceExited  EventType = "MAINT_EXITED"  // Exited maintenance mode

	// Utility events
	EventLog       EventType = "LOG"        // All logging goes through this
	EventError     EventType = "ERROR"      // Errors
	EventIPChanged EventType = "IP_CHANGED" // Container IP address changed
)

// Event represents a registry event with associated data
type Event struct {
	Type      EventType
	Data      map[string]interface{}
	Timestamp time.Time
}

// EventHandler is a function that handles registry events
type EventHandler func(event Event)

// RouteConfig stores route configuration for re-registration
type RouteConfig struct {
	Domains    []string
	Path       string
	BackendURL string
	Priority   int
}

// HealthCheckConfig stores health check configuration
type HealthCheckConfig struct {
	RouteID  string
	Path     string
	Interval string
	Timeout  string
}

// RegistryClientV2 handles v2 protocol communication with the registry
//
// Architecture:
//   - Single persistent TCP connection (conn) used for ALL communications
//   - Connection established during Init() and maintained via StartKeepalive()
//   - Automatic reconnection with exponential backoff on failure
//   - All methods (AddRoute, MaintenanceEnter, etc.) use the same connection
//   - Thread-safe with mutex protection for concurrent access
//
// Communication Pattern:
//   - Main.go interacts ONLY via events - zero direct proxy coupling
//   - Registry client handles all protocol details and error recovery
//   - Supports granular maintenance mode (ALL, specific routes, domains)
type RegistryClientV2 struct {
	conn      net.Conn // Single persistent TCP connection for all communications
	sessionID string   // Session ID from registration
	scanner   *bufio.Scanner
	localIP   string // The container's IP on the web-net network
	detectIP  func() string

	// Event handling
	handlers map[EventType][]EventHandler
	mu       sync.RWMutex

	// Retry mechanism
	registryAddr    string
	serviceName     string
	instanceName    string
	maintenancePort int
	metadata        map[string]interface{}
	done            chan struct{}

	// Configuration storage for re-registration
	storedRoutes       []RouteConfig
	storedHealthChecks map[string]HealthCheckConfig // keyed by routeID
	storedOptions      map[string]string            // key-value pairs
	routeIDs           map[string]string            // map route config to route ID
	configMu           sync.Mutex                   // protects stored configuration

	// Maintenance mode state
	inMaintenanceMode  bool
	maintenanceTarget  string
	maintenancePageURL string
	maintenancePending bool // a local maintenance change not confirmed by the registry

	// Logging
	debug     bool   // Enable verbose logging
	logPrefix string // Prefix for log messages

	// Reconnection control
	reconnectMu   sync.Mutex // Protects reconnecting flag
	wireMu        sync.Mutex // Serializes complete request/response exchanges and connection replacement.
	closeOnce     sync.Once
	keepaliveOnce sync.Once
}

const (
	heartbeatInterval   = 5 * time.Second
	pingTimeout         = 3 * time.Second
	dialTimeout         = 3 * time.Second
	registrationTimeout = 5 * time.Second
	commandTimeout      = 30 * time.Second
	maxRetryDelay       = 15 * time.Second
)

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Second
	for i := 1; i < attempt && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	// Equal jitter preserves a nonzero delay and caps it at maxRetryDelay.
	return delay/2 + time.Duration(rand.Int63n(int64(delay/2)+1))
}

func (c *RegistryClientV2) waitRetry(delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-c.done:
		return false
	case <-timer.C:
		return true
	}
}

func (c *RegistryClientV2) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// dialWithRetry retries until successful or Close is called.
func (c *RegistryClientV2) dialWithRetry(addr string, attemptOffset int) (net.Conn, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	if attemptOffset < 1 {
		attemptOffset = 1
	}
	dialer := net.Dialer{Timeout: dialTimeout, KeepAlive: 10 * time.Second}
	for attempt := attemptOffset; ; attempt++ {
		if c.closed() {
			return nil, net.ErrClosed
		}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			if c.closed() {
				_ = conn.Close()
				return nil, net.ErrClosed
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		delay := retryDelay(attempt)
		if attempt == 5 {
			c.emit(Event{Type: EventExtendedRetry, Data: map[string]interface{}{"interval": maxRetryDelay.String()}, Timestamp: time.Now()})
		}
		fmt.Printf("[client] Connection failed (attempt %d): %v - retrying in %v...\n", attempt, err, delay)
		c.emit(Event{Type: EventRetrying, Data: map[string]interface{}{"attempt": attempt, "error": err.Error()}, Timestamp: time.Now()})
		if !c.waitRetry(delay) {
			return nil, net.ErrClosed
		}
	}
}

// All helpers ending in Locked require wireMu.
func (c *RegistryClientV2) invalidateLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.conn = nil
	c.scanner = nil
}

func (c *RegistryClientV2) beginCommand(timeout time.Duration) error {
	c.wireMu.Lock()
	if c.closed() || c.conn == nil || c.scanner == nil {
		c.wireMu.Unlock()
		return fmt.Errorf("registry not connected")
	}
	if err := c.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		c.invalidateLocked()
		c.wireMu.Unlock()
		return err
	}
	return nil
}

func (c *RegistryClientV2) finishCommand() {
	if c.conn != nil {
		_ = c.conn.SetDeadline(time.Time{})
	}
	c.wireMu.Unlock()
}

func (c *RegistryClientV2) writeLocked(data []byte) (int, error) {
	if c.conn == nil {
		return 0, net.ErrClosed
	}
	n, err := c.conn.Write(data)
	if err != nil {
		c.invalidateLocked()
	}
	return n, err
}

func (c *RegistryClientV2) scanLocked() bool {
	if c.scanner != nil && c.scanner.Scan() {
		return true
	}
	c.invalidateLocked()
	return false
}

// getContainerIP detects the container's IP address on the web-net network (10.2.2.0/24)
func getContainerIP() string {
	// Try to get IP from network interfaces
	// We specifically want the IP on web-net (10.2.2.0/24)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		fmt.Printf("[client] Warning: failed to get interface addresses: %v\n", err)
		return ""
	}

	// Look for IP in 10.2.2.0/24 subnet (web-net)
	_, webNet, _ := net.ParseCIDR("10.2.2.0/24")

	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil && webNet != nil && webNet.Contains(ipnet.IP) {
				return ipnet.IP.String()
			}
		}
	}

	// Fallback: return first non-loopback IPv4
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				fmt.Printf("[client] Warning: using IP outside web-net: %s\n", ipnet.IP.String())
				return ipnet.IP.String()
			}
		}
	}

	fmt.Print("[client] Warning: no non-loopback IP found\n")
	return ""
}

// NewRegistryClient creates a new registry client without connecting
// Call Init() to establish the connection
// Set debug=true to enable verbose internal logging
func NewRegistryClient(registryAddr string, serviceName string, instanceName string, maintenancePort int, metadata map[string]interface{}, debug bool) *RegistryClientV2 {
	return &RegistryClientV2{
		registryAddr:       registryAddr,
		detectIP:           getContainerIP,
		serviceName:        serviceName,
		instanceName:       instanceName,
		maintenancePort:    maintenancePort,
		metadata:           metadata,
		handlers:           make(map[EventType][]EventHandler),
		done:               make(chan struct{}),
		storedRoutes:       make([]RouteConfig, 0),
		storedHealthChecks: make(map[string]HealthCheckConfig),
		storedOptions:      make(map[string]string),
		routeIDs:           make(map[string]string),
		debug:              debug,
		logPrefix:          fmt.Sprintf("[%s]", serviceName),
	}
}

// Init establishes connection to the registry and registers the service
// Set cleanupOldRoutes to true to remove routes from previous sessions
func (c *RegistryClientV2) Init() error {
	return c.InitWithCleanup(true)
}

// InitWithCleanup establishes connection with optional route cleanup
func (c *RegistryClientV2) InitWithCleanup(cleanupOldRoutes bool) error {
	c.wireMu.Lock()
	localIP := c.detectIP()
	if localIP == "" {
		c.wireMu.Unlock()
		return fmt.Errorf("failed to detect container IP address")
	}
	c.localIP = localIP
	if c.instanceName == "" {
		c.instanceName = localIP
	}
	err := c.connect()
	c.wireMu.Unlock()
	if err != nil {
		return err
	}
	if cleanupOldRoutes {
		if err := c.CleanupOldRoutes(); err != nil {
			fmt.Printf("[client] Warning: failed to cleanup old routes: %v\n", err)
		}
	}
	return nil
}

// connect performs the actual TCP connection and registration
func (c *RegistryClientV2) connect() error {
	conn, err := c.dialWithRetry(c.registryAddr, 1)
	if err != nil {
		return err
	}

	// Enable TCP keepalive on client side
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(10 * time.Second)
	}

	_ = conn.SetDeadline(time.Now().Add(registrationTimeout))
	scanner := bufio.NewScanner(conn)

	// Register
	metadataJSON, _ := json.Marshal(c.metadata)
	registerCmd := fmt.Sprintf("REGISTER|%s|%s|%d|%s\n", c.serviceName, c.instanceName, c.maintenancePort, string(metadataJSON))
	if _, err := conn.Write([]byte(registerCmd)); err != nil {
		_ = conn.Close()
		return err
	}

	if !scanner.Scan() {
		_ = conn.Close()
		return fmt.Errorf("no response from registry")
	}

	response := scanner.Text()
	parts := strings.Split(response, "|")
	if len(parts) < 2 || parts[0] != "ACK" {
		_ = conn.Close()
		return fmt.Errorf("registration failed: %s", response)
	}

	sessionID := parts[1]
	fmt.Printf("[client] Registered with session ID: %s\n", sessionID)

	_ = conn.SetDeadline(time.Time{})
	c.invalidateLocked()
	c.conn = conn
	c.sessionID = sessionID
	c.scanner = scanner

	// Emit connected event
	c.emit(Event{
		Type:      EventConnected,
		Data:      map[string]interface{}{"session_id": sessionID, "local_ip": c.localIP},
		Timestamp: time.Now(),
	})

	return nil
}

// log logs a message via event system if debug is enabled
func (c *RegistryClientV2) log(level string, format string, args ...interface{}) {
	if !c.debug && level == "debug" {
		return // Skip debug logs if debug mode is off
	}

	message := fmt.Sprintf(format, args...)
	c.emit(Event{
		Type: EventLog,
		Data: map[string]interface{}{
			"level":   level,
			"message": message,
		},
		Timestamp: time.Now(),
	})
}

// logDebug logs debug-level messages (only if debug=true)
func (c *RegistryClientV2) logDebug(format string, args ...interface{}) {
	c.log("debug", format, args...)
}

// logInfo logs informational messages
func (c *RegistryClientV2) logInfo(format string, args ...interface{}) {
	c.log("info", format, args...)
}

// logWarn logs warning messages
func (c *RegistryClientV2) logWarn(format string, args ...interface{}) {
	c.log("warn", format, args...)
}

// logError logs error messages and emits error event
func (c *RegistryClientV2) logError(format string, args ...interface{}) {
	message := fmt.Sprintf(format, args...)
	c.log("error", format, args...)
	c.emit(Event{
		Type: EventError,
		Data: map[string]interface{}{
			"message": message,
		},
		Timestamp: time.Now(),
	})
}

// logEvent is deprecated - kept for compatibility
func (c *RegistryClientV2) logEvent(level string, message string, data map[string]interface{}) {
	if data == nil {
		data = make(map[string]interface{})
	}
	data["level"] = level
	data["message"] = message

	c.emit(Event{
		Type:      EventLog,
		Data:      data,
		Timestamp: time.Now(),
	})
}

// errorEvent emits an error event for main.go to handle
func (c *RegistryClientV2) errorEvent(message string, err error, data map[string]interface{}) {
	if data == nil {
		data = make(map[string]interface{})
	}
	data["message"] = message
	if err != nil {
		data["error"] = err.Error()
	}

	c.emit(Event{
		Type:      EventError,
		Data:      data,
		Timestamp: time.Now(),
	})
}

// CleanupOldRoutes removes all routes from previous sessions
// This is useful when restarting to avoid stale route configurations
func (c *RegistryClientV2) CleanupOldRoutes() error {
	fmt.Print("[client] Checking for old routes to cleanup...\n")

	// List all current routes
	routes, err := c.ListRoutes()
	if err != nil {
		return fmt.Errorf("failed to list routes: %w", err)
	}

	if len(routes) == 0 {
		fmt.Print("[client] No old routes found\n")
		return nil
	}

	fmt.Printf("[client] Found %d routes from previous session(s)\n", len(routes))

	// Remove all old routes
	for _, route := range routes {
		if routeMap, ok := route.(map[string]interface{}); ok {
			if routeID, ok := routeMap["id"].(string); ok {
				fmt.Printf("[client] Removing old route: %s\n", routeID)
				if err := c.RemoveRoute(routeID); err != nil {
					fmt.Printf("[client] Warning: failed to remove route %s: %v\n", routeID, err)
					// Continue removing other routes
				}
			}
		}
	}

	// Apply the removal
	if err := c.ApplyConfig(); err != nil {
		return fmt.Errorf("failed to apply route cleanup: %w", err)
	}

	fmt.Print("[client] Old routes cleaned up successfully\n")
	return nil
}

// AddRoute stages and applies a new route
func (c *RegistryClientV2) AddRoute(domains []string, path string, backendURL string, priority int) (string, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return "", err
	}
	defer c.finishCommand()
	routeConfig := RouteConfig{Domains: append([]string(nil), domains...), Path: path, BackendURL: backendURL, Priority: priority}
	configKey := fmt.Sprintf("%v|%s|%s", domains, path, backendURL)

	// Send to registry
	domainStr := strings.Join(domains, ",")
	cmd := fmt.Sprintf("ROUTE_ADD|%s|%s|%s|%s|%d\n", c.sessionID, domainStr, path, backendURL, priority)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return "", fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return "", fmt.Errorf("add route failed: %s", response)
	}

	if parts[0] != "ROUTE_OK" {
		return "", fmt.Errorf("unexpected response: %s", response)
	}

	routeID := ""
	if len(parts) > 1 {
		routeID = parts[1]
	}

	// Store routeID mapping
	c.configMu.Lock()
	c.routeIDs[configKey] = routeID
	c.storedRoutes = append(c.storedRoutes, routeConfig)
	c.configMu.Unlock()

	// Emit route added event
	c.emit(Event{
		Type: EventRouteAdded,
		Data: map[string]interface{}{
			"route_id":    routeID,
			"domains":     domains,
			"path":        path,
			"backend_url": backendURL,
			"priority":    priority,
		},
		Timestamp: time.Now(),
	})

	return routeID, nil
}

// AddRouteBulk adds multiple routes in bulk
func (c *RegistryClientV2) AddRouteBulk(routes []map[string]interface{}) ([]map[string]string, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	routesJSON, _ := json.Marshal(routes)
	cmd := fmt.Sprintf("ROUTE_ADD_BULK|%s|%s\n", c.sessionID, string(routesJSON))
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("bulk add failed: %s", response)
	}

	var results []map[string]string
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &results)
	}

	return results, nil
}

// ListRoutes gets all routes (active and staged)
func (c *RegistryClientV2) ListRoutes() ([]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("ROUTE_LIST|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("list routes failed: %s", response)
	}

	var routes []interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &routes)
	}

	return routes, nil
}

// RemoveRoute removes a route
func (c *RegistryClientV2) RemoveRoute(routeID string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("ROUTE_REMOVE|%s|%s\n", c.sessionID, routeID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("remove route failed: %s", response)
	}

	return nil
}

// UpdateRoute updates a route field
func (c *RegistryClientV2) UpdateRoute(routeID string, field string, value string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("ROUTE_UPDATE|%s|%s|%s|%s\n", c.sessionID, routeID, field, value)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("update route failed: %s", response)
	}

	return nil
}

// SetHeaders sets response headers
func (c *RegistryClientV2) SetHeaders(headerName string, headerValue string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("HEADERS_SET|%s|ALL|%s|%s\n", c.sessionID, headerName, headerValue)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("set headers failed: %s", response)
	}

	return nil
}

// SetOptions sets configuration options
func (c *RegistryClientV2) SetOptions(key string, value string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("OPTIONS_SET|%s|ALL|%s|%s\n", c.sessionID, key, value)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("set options failed: %s", response)
	}

	// Store option for re-registration
	c.configMu.Lock()
	c.storedOptions[key] = value
	c.configMu.Unlock()

	return nil
}

// SetHealthCheck configures health checks for a route
func (c *RegistryClientV2) SetHealthCheck(routeID string, path string, interval string, timeout string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("HEALTH_SET|%s|%s|%s|%s|%s\n", c.sessionID, routeID, path, interval, timeout)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("set health check failed: %s", response)
	}

	// Store health check configuration
	c.configMu.Lock()
	c.storedHealthChecks[routeID] = HealthCheckConfig{
		RouteID:  routeID,
		Path:     path,
		Interval: interval,
		Timeout:  timeout,
	}
	c.configMu.Unlock()

	// Emit health check set event
	c.emit(Event{
		Type: EventHealthCheckSet,
		Data: map[string]interface{}{
			"route_id": routeID,
			"path":     path,
			"interval": interval,
			"timeout":  timeout,
		},
		Timestamp: time.Now(),
	})

	return nil
}

// SetRateLimit configures rate limiting for a route
func (c *RegistryClientV2) SetRateLimit(routeID string, requests int, window string) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("RATELIMIT_SET|%s|%s|%d|%s\n", c.sessionID, routeID, requests, window)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("set rate limit failed: %s", response)
	}

	return nil
}

// SetCircuitBreaker configures circuit breaker for a route
func (c *RegistryClientV2) SetCircuitBreaker(routeID string, threshold int, timeout string, halfOpenRequests int) error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CIRCUIT_BREAKER_SET|%s|%s|%d|%s|%d\n", c.sessionID, routeID, threshold, timeout, halfOpenRequests)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("set circuit breaker failed: %s", response)
	}

	return nil
}

// ValidateConfig validates the staged configuration
func (c *RegistryClientV2) ValidateConfig() error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CONFIG_VALIDATE|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("validation failed: %s", response)
	}

	return nil
}

// ApplyConfig applies all staged configuration changes
func (c *RegistryClientV2) ApplyConfig() error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CONFIG_APPLY|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("apply config failed: %s", response)
	}

	fmt.Print("[client] Configuration applied\n")

	// Emit config applied event
	c.emit(Event{
		Type:      EventConfigApplied,
		Data:      map[string]interface{}{},
		Timestamp: time.Now(),
	})

	return nil
}

// RollbackConfig discards all staged changes
func (c *RegistryClientV2) RollbackConfig() error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CONFIG_ROLLBACK|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("rollback config failed: %s", response)
	}

	return nil
}

// ConfigDiff shows differences between staged and active
func (c *RegistryClientV2) ConfigDiff() (map[string]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CONFIG_DIFF|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("config diff failed: %s", response)
	}

	var diff map[string]interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &diff)
	}

	return diff, nil
}

// DrainStart initiates graceful drain
func (c *RegistryClientV2) DrainStart(durationSeconds int) (time.Time, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return time.Time{}, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("DRAIN_START|%s|%d\n", c.sessionID, durationSeconds)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return time.Time{}, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return time.Time{}, fmt.Errorf("drain start failed: %s", response)
	}

	// Response format: DRAIN_OK|completion_time
	var completionTime time.Time
	if parts[0] == "DRAIN_OK" && len(parts) > 1 {
		completionTime, _ = time.Parse(time.RFC3339, parts[1])
	}

	return completionTime, nil
}

// DrainStatus gets the current drain status
func (c *RegistryClientV2) DrainStatus() (map[string]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("DRAIN_STATUS|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("drain status failed: %s", response)
	}

	var status map[string]interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &status)
	}

	return status, nil
}

// DrainCancel cancels the ongoing drain
func (c *RegistryClientV2) DrainCancel() error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("DRAIN_CANCEL|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("drain cancel failed: %s", response)
	}

	return nil
}

// MaintenanceEnter puts service in maintenance mode for specific target
// target can be "ALL" to affect all routes, or a specific route like "/admin"
// Examples:
//   - MaintenanceEnter("ALL") - puts entire service in maintenance
//   - MaintenanceEnter("/admin") - puts only /admin route in maintenance
//   - MaintenanceEnter("domain.com") - puts specific domain in maintenance
func (c *RegistryClientV2) MaintenanceEnter(target string) error {
	return c.MaintenanceEnterWithURL(target, "")
}

// MaintenanceEnterAll is a convenience method to put the entire service in maintenance mode
func (c *RegistryClientV2) MaintenanceEnterAll() error {
	return c.MaintenanceEnterWithURL("ALL", "")
}

// MaintenanceEnterRoute puts a specific route in maintenance mode
func (c *RegistryClientV2) MaintenanceEnterRoute(route string) error {
	return c.MaintenanceEnterWithURL(route, "")
}

// MaintenanceEnterWithURL puts service in maintenance mode with custom page URL
// Waits for proxy confirmation with 30s timeout. If proxy is unreachable, enters local maintenance mode.
// The target parameter specifies what to put in maintenance:
//   - "ALL" - entire service
//   - "/path" - specific route path
//   - "domain.com" - specific domain
//
// All communication uses the persistent TCP connection established during Init()
func (c *RegistryClientV2) MaintenanceEnterWithURL(target string, maintenancePageURL string) error {
	c.wireMu.Lock()
	defer c.finishCommand()
	if c.conn != nil {
		_ = c.conn.SetDeadline(time.Now().Add(commandTimeout))
	}
	return c.maintenanceEnterLocked(target, maintenancePageURL)
}

func (c *RegistryClientV2) maintenanceEnterLocked(target string, maintenancePageURL string) error {
	c.logInfo("Entering maintenance mode: target=%s", target)

	// Track maintenance mode state immediately
	c.configMu.Lock()
	c.inMaintenanceMode = true
	c.maintenancePending = true
	c.maintenanceTarget = target
	c.maintenancePageURL = maintenancePageURL
	c.configMu.Unlock()

	// Try to send command to proxy
	cmd := fmt.Sprintf("MAINT_ENTER|%s|%s|%s\n", c.sessionID, target, maintenancePageURL)
	if c.conn == nil {
		c.logWarn("No proxy connection - maintenance mode active locally only")
		c.emit(Event{
			Type: EventMaintenanceEntered,
			Data: map[string]interface{}{
				"target": target,
				"mode":   "local",
			},
			Timestamp: time.Now(),
		})
		return nil
	}

	_, err := c.writeLocked([]byte(cmd))
	if err != nil {
		c.logWarn("Failed to communicate with proxy - maintenance mode active locally only: %v", err)
		c.emit(Event{
			Type: EventMaintenanceEntered,
			Data: map[string]interface{}{
				"target":               target,
				"maintenance_page_url": maintenancePageURL,
				"reason":               "proxy_communication_failed",
				"error":                err.Error(),
			},
			Timestamp: time.Now(),
		})
		return nil
	}

	// Set 30s timeout for proxy response
	waitTimeout := 30 * time.Second
	deadline := time.Now().Add(waitTimeout)

	// Set read deadline on the underlying connection
	if conn, ok := c.conn.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = conn.SetReadDeadline(deadline)
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	}

	// Try to read ACK response
	if !c.scanLocked() {
		c.logWarn("No ACK from proxy within 30s - maintenance mode active locally only")
		c.emit(Event{
			Type: EventMaintenanceEntered,
			Data: map[string]interface{}{
				"target": target,
				"mode":   "local",
			},
			Timestamp: time.Now(),
		})
		return nil
	}

	response := c.scanner.Text()
	if response != "ACK" {
		if strings.HasPrefix(response, "ERROR") {
			c.logWarn("Proxy rejected maintenance - maintenance mode active locally only: %s", response)
			c.emit(Event{
				Type: EventMaintenanceEntered,
				Data: map[string]interface{}{
					"target": target,
					"mode":   "local",
				},
				Timestamp: time.Now(),
			})
			return nil
		}
	}

	// Wait for MAINT_OK confirmation from proxy
	for c.scanLocked() {
		event := c.scanner.Text()
		// go-proxy sends "MAINT_OK|target" so use prefix check
		if strings.HasPrefix(event, "MAINT_OK") {
			c.configMu.Lock()
			c.maintenancePending = false
			c.configMu.Unlock()
			c.logInfo("Maintenance mode confirmed by proxy")
			c.emit(Event{
				Type: EventMaintenanceEntered,
				Data: map[string]interface{}{
					"target": target,
					"mode":   "proxy",
				},
				Timestamp: time.Now(),
			})
			return nil
		}
		if strings.HasPrefix(event, "ERROR") {
			c.logWarn("Proxy error during maintenance: %s - maintenance active locally only", event)
			c.emit(Event{
				Type: EventMaintenanceEntered,
				Data: map[string]interface{}{
					"target": target,
					"mode":   "local",
				},
				Timestamp: time.Now(),
			})
			return nil
		}
	}

	// Timeout - maintenance mode active locally
	c.logWarn("Proxy confirmation timeout - maintenance mode active locally only")
	c.emit(Event{
		Type: EventMaintenanceEntered,
		Data: map[string]interface{}{
			"target": target,
			"mode":   "local",
		},
		Timestamp: time.Now(),
	})

	return nil
}

// MaintenanceExit exits maintenance mode for specific target
// target can be "ALL" to exit maintenance for all routes, or a specific route like "/admin"
// Examples:
//   - MaintenanceExit("ALL") - exits maintenance for entire service
//   - MaintenanceExit("/admin") - exits maintenance only for /admin route
//   - MaintenanceExit("domain.com") - exits maintenance for specific domain
//
// All communication uses the persistent TCP connection established during Init()
func (c *RegistryClientV2) MaintenanceExit(target string) error {
	c.wireMu.Lock()
	defer c.finishCommand()
	if c.conn != nil {
		_ = c.conn.SetDeadline(time.Now().Add(commandTimeout))
	}
	c.logInfo("Exiting maintenance mode: target=%s", target)

	// Update maintenance mode state
	c.configMu.Lock()
	c.inMaintenanceMode = false
	c.maintenancePending = true
	c.maintenanceTarget = ""
	c.maintenancePageURL = ""
	c.configMu.Unlock()

	// Try to send command to proxy
	if c.conn == nil {
		c.logInfo("Exited maintenance mode (no proxy connection)")
		c.emit(Event{
			Type:      EventMaintenanceExited,
			Data:      map[string]interface{}{"target": target},
			Timestamp: time.Now(),
		})
		return nil
	}

	cmd := fmt.Sprintf("MAINT_EXIT|%s|%s\n", c.sessionID, target)
	_, err := c.writeLocked([]byte(cmd))
	if err != nil {
		c.logWarn("Failed to communicate with proxy for maintenance exit: %v", err)
		c.emit(Event{
			Type:      EventMaintenanceExited,
			Data:      map[string]interface{}{"target": target},
			Timestamp: time.Now(),
		})
		return nil
	}

	// Update maintenance mode state
	c.configMu.Lock()
	c.inMaintenanceMode = false
	c.maintenanceTarget = ""
	c.maintenancePageURL = ""
	c.configMu.Unlock()

	if !c.scanLocked() {
		c.errorEvent("No response from proxy for maintenance exit", nil, nil)
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if response != "ACK" {
		if strings.HasPrefix(response, "ERROR") {
			c.errorEvent("Proxy rejected maintenance exit", fmt.Errorf("%s", response), nil)
			return fmt.Errorf("maintenance exit failed: %s", response)
		}
	}

	// Wait for MAINT_OK confirmation. Set timeout
	waitTimeout := 10 * time.Second
	if conn, ok := c.conn.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = conn.SetReadDeadline(time.Now().Add(waitTimeout))
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	}

	for c.scanLocked() {
		event := c.scanner.Text()
		// go-proxy sends "MAINT_OK|target" so use prefix check
		if strings.HasPrefix(event, "MAINT_OK") {
			c.configMu.Lock()
			c.maintenancePending = false
			c.configMu.Unlock()
			c.logEvent("info", "Proxy confirmed maintenance exit", map[string]interface{}{
				"target": target,
			})
			// Emit maintenance proxy exited event
			c.emit(Event{
				Type:      EventMaintenanceExited,
				Data:      map[string]interface{}{"target": target, "event": event},
				Timestamp: time.Now(),
			})
			return nil
		}
		if strings.HasPrefix(event, "ERROR") {
			c.errorEvent("Proxy error during maintenance exit", fmt.Errorf("%s", event), nil)
			return fmt.Errorf("maintenance exit failed: %s", event)
		}
	}

	c.logEvent("warn", "No confirmation from proxy for maintenance exit", nil)
	return fmt.Errorf("no MAINT_OK received")
}

// MaintenanceExitAll is a convenience method to exit maintenance mode for the entire service
func (c *RegistryClientV2) MaintenanceExitAll() error {
	return c.MaintenanceExit("ALL")
}

// MaintenanceExitRoute exits maintenance mode for a specific route
func (c *RegistryClientV2) MaintenanceExitRoute(route string) error {
	return c.MaintenanceExit(route)
}

// MaintenanceStatus gets maintenance status
// Uses the persistent TCP connection for the query
func (c *RegistryClientV2) MaintenanceStatus() (map[string]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("MAINT_STATUS|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("maintenance status failed: %s", response)
	}

	var status map[string]interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &status)
	}

	return status, nil
}

// GetStats retrieves statistics for the service
func (c *RegistryClientV2) GetStats() ([]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("STATS_GET|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("get stats failed: %s", response)
	}

	var stats []interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &stats)
	}

	return stats, nil
}

// TestBackend tests if a backend is reachable
func (c *RegistryClientV2) TestBackend(backendURL string) (map[string]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("BACKEND_TEST|%s|%s\n", c.sessionID, backendURL)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if len(parts) < 1 {
		return nil, fmt.Errorf("invalid response")
	}

	var result map[string]interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &result)
	}

	return result, nil
}

// SessionInfo gets session information
func (c *RegistryClientV2) SessionInfo() (map[string]interface{}, error) {
	if err := c.beginCommand(commandTimeout); err != nil {
		return nil, err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("SESSION_INFO|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return nil, fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	parts := strings.Split(response, "|")
	if parts[0] == "ERROR" {
		return nil, fmt.Errorf("session info failed: %s", response)
	}

	var info map[string]interface{}
	if len(parts) > 1 {
		_ = json.Unmarshal([]byte(parts[1]), &info)
	}

	return info, nil
}

// Ping keeps the connection alive
func (c *RegistryClientV2) Ping() error {
	if err := c.beginCommand(pingTimeout); err != nil {
		return err
	}
	defer c.finishCommand()

	cmd := fmt.Sprintf("PING|%s\n", c.sessionID)
	if _, err := c.writeLocked([]byte(cmd)); err != nil {
		return fmt.Errorf("ping write failed: %w", err)
	}

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if response != "PONG" {
		c.invalidateLocked()
		return fmt.Errorf("unexpected response to ping: %s", response)
	}

	return nil
}

// Shutdown gracefully shuts down the service
func (c *RegistryClientV2) Shutdown() error {
	if err := c.beginCommand(commandTimeout); err != nil {
		return err
	}
	defer c.finishCommand()
	cmd := fmt.Sprintf("CLIENT_SHUTDOWN|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response from registry")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("shutdown failed: %s", response)
	}

	c.invalidateLocked()
	c.closeOnce.Do(func() { close(c.done) })

	// Emit disconnected event
	c.emit(Event{
		Type:      EventDisconnected,
		Data:      map[string]interface{}{"reason": "shutdown"},
		Timestamp: time.Now(),
	})

	return nil
}

// Close closes the connection and stops the keepalive loop
func (c *RegistryClientV2) Close() {
	c.closeOnce.Do(func() { close(c.done) })
	c.wireMu.Lock()
	c.invalidateLocked()
	c.wireMu.Unlock()
	c.emit(Event{Type: EventDisconnected, Data: map[string]interface{}{"reason": "close"}, Timestamp: time.Now()})
}

// On registers an event handler for a specific event type
func (c *RegistryClientV2) On(eventType EventType, handler EventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[eventType] = append(c.handlers[eventType], handler)
}

// Off removes all handlers for a specific event type
func (c *RegistryClientV2) Off(eventType EventType) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.handlers, eventType)
}

// emit triggers all handlers for a specific event
func (c *RegistryClientV2) emit(event Event) {
	c.mu.RLock()
	handlers := append([]EventHandler(nil), c.handlers[event.Type]...)
	c.mu.RUnlock()

	for _, handler := range handlers {
		// Run handlers in goroutines to avoid blocking
		go handler(event)
	}
}

// GetLocalIP returns the detected container IP address
func (c *RegistryClientV2) GetLocalIP() string {
	c.wireMu.Lock()
	defer c.wireMu.Unlock()
	return c.localIP
}

// BuildBackendURL builds a backend URL using the container's IP and specified port
func (c *RegistryClientV2) BuildBackendURL(port string) string {
	return fmt.Sprintf("http://%s:%s", c.GetLocalIP(), port)
}

// BuildMaintenanceURL builds a maintenance URL using the container's IP and specified port
func (c *RegistryClientV2) BuildMaintenanceURL(port string) string {
	return fmt.Sprintf("http://%s:%s/", c.GetLocalIP(), port)
}

// StartKeepalive starts the keepalive loop with automatic retry mechanism
func (c *RegistryClientV2) StartKeepalive() {
	c.keepaliveOnce.Do(c.keepaliveLoop)
}

func (c *RegistryClientV2) keepaliveLoop() {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if err := c.Ping(); err != nil {
				if c.closed() {
					return
				}
				fmt.Printf("[client] Keepalive failed: %v\n", err)
				c.emit(Event{Type: EventRetrying, Data: map[string]interface{}{"attempt": 1, "error": err.Error()}, Timestamp: time.Now()})
				// Never ping a connection while it is being replaced or replayed.
				c.handleReconnect()
				ticker.Reset(heartbeatInterval)
			}
		}
	}
}

func (c *RegistryClientV2) handleReconnect() {
	for attempt := 1; !c.closed(); attempt++ {
		if err := c.reconnect(); err != nil {
			if c.closed() {
				return
			}
			fmt.Printf("[client] Reconnection failed: %v\n", err)
			if !c.waitRetry(retryDelay(attempt)) {
				return
			}
			continue
		}
		c.wireMu.Lock()
		sessionID := c.sessionID
		c.wireMu.Unlock()
		c.emit(Event{Type: EventReconnected, Data: map[string]interface{}{"session_id": sessionID}, Timestamp: time.Now()})
		fmt.Print("[client] Successfully reconnected to registry\n")
		return
	}
}

func (c *RegistryClientV2) reconnect() error {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	c.wireMu.Lock()
	c.invalidateLocked()
	currentIP := c.detectIP()
	if currentIP == "" || currentIP != c.localIP {
		oldIP := c.localIP
		c.wireMu.Unlock()
		c.emit(Event{Type: EventIPChanged, Data: map[string]interface{}{"old_ip": oldIP, "new_ip": currentIP}, Timestamp: time.Now()})
		return fmt.Errorf("local IP changed or unavailable; restart client to rebuild backend configuration")
	}
	c.wireMu.Unlock()

	conn, err := c.dialWithRetry(c.registryAddr, 1)
	if err != nil {
		return err
	}
	c.wireMu.Lock()
	defer c.finishCommand()
	if c.closed() {
		_ = conn.Close()
		return net.ErrClosed
	}
	c.conn = conn
	c.scanner = bufio.NewScanner(conn)
	// A failed attempt must not leave a partially registered session usable.
	success := false
	defer func() {
		if !success {
			c.invalidateLocked()
		}
	}()
	if err := conn.SetDeadline(time.Now().Add(registrationTimeout)); err != nil {
		return err
	}

	c.configMu.Lock()
	pending := c.maintenancePending
	c.configMu.Unlock()
	if c.sessionID != "" && !pending {
		if _, err := c.writeLocked([]byte(fmt.Sprintf("RECONNECT|%s\n", c.sessionID))); err != nil {
			return err
		}
		if !c.scanLocked() {
			return fmt.Errorf("no response to reconnect")
		}
		response := c.scanner.Text()
		if response == "OK" {
			success = true
			c.emit(Event{Type: EventConnected, Data: map[string]interface{}{"session_id": c.sessionID, "local_ip": c.localIP, "reconnected": true}, Timestamp: time.Now()})
			return nil
		}
		// Old servers reject RECONNECT on a fresh socket before REGISTER.
		if response != "REREGISTER" && response != "ERROR|no session" {
			return fmt.Errorf("reconnect rejected: %s", response)
		}
	}
	metadataJSON, err := json.Marshal(c.metadata)
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("REGISTER|%s|%s|%d|%s\n", c.serviceName, c.instanceName, c.maintenancePort, string(metadataJSON))
	if _, err := c.writeLocked([]byte(cmd)); err != nil {
		return err
	}
	if !c.scanLocked() {
		return fmt.Errorf("no response to registration")
	}
	parts := strings.SplitN(c.scanner.Text(), "|", 2)
	if len(parts) != 2 || parts[0] != "ACK" || parts[1] == "" {
		return fmt.Errorf("registration failed: %v", parts)
	}
	sessionID := parts[1]
	c.sessionID = sessionID
	// If replay fails, force fresh registration next time, not reuse of an incomplete session.
	defer func() {
		if !success {
			c.sessionID = ""
		}
	}()
	if err := c.conn.SetDeadline(time.Now().Add(commandTimeout)); err != nil {
		return err
	}
	if err := c.replayConfiguration(); err != nil {
		return fmt.Errorf("replay failed: %w", err)
	}
	if err := c.restoreMaintenanceModeIfNeeded(); err != nil {
		return fmt.Errorf("maintenance restore failed: %w", err)
	}
	c.configMu.Lock()
	c.maintenancePending = false
	c.configMu.Unlock()
	success = true
	c.emit(Event{Type: EventConnected, Data: map[string]interface{}{"session_id": sessionID, "local_ip": c.localIP, "reregistered": true}, Timestamp: time.Now()})
	return nil
}

// replayConfiguration re-applies all stored routes, health checks, and options after re-registration
func (c *RegistryClientV2) replayConfiguration() error {
	c.configMu.Lock()
	defer c.configMu.Unlock()

	fmt.Print("[client] Replaying stored configuration...\n")

	// Build a replacement mapping without destroying the previous one on failure.
	newRouteIDs := make(map[string]string)
	oldToNew := make(map[string]string)

	// Re-add all routes
	for _, route := range c.storedRoutes {
		domainStr := strings.Join(route.Domains, ",")
		cmd := fmt.Sprintf("ROUTE_ADD|%s|%s|%s|%s|%d\n", c.sessionID, domainStr, route.Path, route.BackendURL, route.Priority)
		_, _ = c.writeLocked([]byte(cmd))

		if !c.scanLocked() {
			return fmt.Errorf("no response for route add")
		}

		response := c.scanner.Text()
		parts := strings.Split(response, "|")
		if len(parts) < 2 || parts[0] != "ROUTE_OK" || parts[1] == "" {
			return fmt.Errorf("route add failed: %s", response)
		}

		routeID := ""
		if len(parts) > 1 {
			routeID = parts[1]
		}

		configKey := fmt.Sprintf("%v|%s|%s", route.Domains, route.Path, route.BackendURL)
		newRouteIDs[configKey] = routeID
		if old, ok := c.routeIDs[configKey]; ok {
			oldToNew[old] = routeID
		}
		fmt.Printf("[client] Re-added route: %v%s -> %s (ID: %s)\n", route.Domains, route.Path, route.BackendURL, routeID)
	}

	// Reapply each health check to its original logical route, not a random one.
	newHealthChecks := make(map[string]HealthCheckConfig)
	for oldID, hc := range c.storedHealthChecks {
		newID, ok := oldToNew[oldID]
		if !ok {
			return fmt.Errorf("no re-added route for health check %s", oldID)
		}
		cmd := fmt.Sprintf("HEALTH_SET|%s|%s|%s|%s|%s\n", c.sessionID, newID, hc.Path, hc.Interval, hc.Timeout)
		if _, err := c.writeLocked([]byte(cmd)); err != nil {
			return err
		}
		if !c.scanLocked() {
			return fmt.Errorf("no response for health check")
		}
		response := c.scanner.Text()
		if response != "OK" && response != "HEALTH_OK" {
			return fmt.Errorf("health check failed: %s", response)
		}
		hc.RouteID = newID
		newHealthChecks[newID] = hc
	}

	// Re-apply options
	for key, value := range c.storedOptions {
		cmd := fmt.Sprintf("OPTIONS_SET|%s|ALL|%s|%s\n", c.sessionID, key, value)
		_, _ = c.writeLocked([]byte(cmd))

		if !c.scanLocked() {
			return fmt.Errorf("no response for options set")
		}

		response := c.scanner.Text()
		if strings.HasPrefix(response, "ERROR") {
			return fmt.Errorf("options set failed: %s", response)
		}
		fmt.Printf("[client] Re-applied option: %s=%s\n", key, value)
	}

	// Apply configuration
	cmd := fmt.Sprintf("CONFIG_APPLY|%s\n", c.sessionID)
	_, _ = c.writeLocked([]byte(cmd))

	if !c.scanLocked() {
		return fmt.Errorf("no response for config apply")
	}

	response := c.scanner.Text()
	if strings.HasPrefix(response, "ERROR") {
		return fmt.Errorf("config apply failed: %s", response)
	}

	c.routeIDs = newRouteIDs
	c.storedHealthChecks = newHealthChecks
	fmt.Print("[client] Configuration replayed and applied successfully\n")
	return nil
}

// IsInMaintenanceMode returns whether the service is currently in maintenance mode
func (c *RegistryClientV2) IsInMaintenanceMode() bool {
	c.configMu.Lock()
	defer c.configMu.Unlock()
	return c.inMaintenanceMode
}

// restoreMaintenanceModeIfNeeded re-enters maintenance mode after reconnection if it was active
func (c *RegistryClientV2) restoreMaintenanceModeIfNeeded() error {
	c.configMu.Lock()
	inMaintenance := c.inMaintenanceMode
	target := c.maintenanceTarget
	pageURL := c.maintenancePageURL
	c.configMu.Unlock()

	if inMaintenance {
		fmt.Printf("[client] Restoring maintenance mode: target=%s\n", target)
		if err := c.conn.SetDeadline(time.Now().Add(commandTimeout)); err != nil {
			return err
		}
		if _, err := c.writeLocked([]byte(fmt.Sprintf("MAINT_ENTER|%s|%s|%s\n", c.sessionID, target, pageURL))); err != nil {
			return err
		}
		if !c.scanLocked() {
			return fmt.Errorf("maintenance ACK missing")
		}
		if response := c.scanner.Text(); response != "ACK" {
			return fmt.Errorf("maintenance rejected: %s", response)
		}
		if !c.scanLocked() {
			return fmt.Errorf("maintenance confirmation missing")
		}
		if response := c.scanner.Text(); !strings.HasPrefix(response, "MAINT_OK") {
			return fmt.Errorf("maintenance confirmation failed: %s", response)
		}
	}

	return nil
}

// Close stops the keepalive loop and closes the connection
