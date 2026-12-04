package dameng

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This fake exercises the same private constructor used by the public native
// factory without replacing global registration or requiring the native SDK.
type connectorTestDriver struct {
	mu             sync.Mutex
	openCalls      int
	connectorCalls int
	connectCalls   int
	dsns           []string
	connectorErr   error
	connectErr     error
	typedNilError  bool
	connect        func(context.Context) error
}

func (d *connectorTestDriver) Open(string) (driver.Conn, error) {
	d.mu.Lock()
	d.openCalls++
	d.mu.Unlock()
	return nil, errors.New("unexpected legacy driver Open")
}

func (d *connectorTestDriver) OpenConnector(dsn string) (driver.Connector, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.connectorCalls++
	d.dsns = append(d.dsns, dsn)
	if d.connectorErr != nil {
		return nil, d.connectorErr
	}
	return &connectorTestSource{driver: d}, nil
}

type connectorTestSource struct {
	driver     *connectorTestDriver
	negotiated int
}

func (c *connectorTestSource) Driver() driver.Driver { return c.driver }
func (c *connectorTestSource) Connect(ctx context.Context) (driver.Conn, error) {
	c.driver.mu.Lock()
	c.driver.connectCalls++
	c.driver.mu.Unlock()
	if c.driver.connect != nil {
		if err := c.driver.connect(ctx); err != nil {
			return nil, err
		}
	}
	if c.driver.connectErr != nil {
		if c.driver.typedNilError {
			var conn *connectorTestConn
			return conn, c.driver.connectErr
		}
		return nil, c.driver.connectErr
	}
	c.negotiated++
	return &connectorTestConn{source: c}, nil
}

type connectorTestConn struct {
	source *connectorTestSource
	closed bool
}

func (c *connectorTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected SQL during connector test")
}
func (c *connectorTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction during connector test")
}
func (c *connectorTestConn) Close() error { c.closed = true; return nil }

func TestResilienceConnectorPhysicalIsolation(t *testing.T) {
	const dsn = "dm://user:private-password@host:5236?schema=DEDICATED"
	base := &connectorTestDriver{}
	connector, err := newPrivateConnector(dsn, base)
	if err != nil {
		t.Fatal(err)
	}
	if connector.Driver() != base || base.openCalls != 0 || base.connectorCalls != 0 || base.connectCalls != 0 {
		t.Fatal("constructing a connector accessed the driver or changed its identity")
	}

	first, err := connector.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := connector.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	a, b := first.(*connectorTestConn), second.(*connectorTestConn)
	if a.source == b.source || a.source.negotiated != 1 || b.source.negotiated != 1 {
		t.Fatal("a later physical connection changed the first connection's negotiation")
	}
	if base.openCalls != 0 || base.connectorCalls != 2 || base.connectCalls != 2 || len(base.dsns) != 2 || base.dsns[0] != dsn || base.dsns[1] != dsn {
		t.Fatal("each physical connection must receive a fresh connector with the requested DSN")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if !b.closed || a.closed || a.source.negotiated != 1 {
		t.Fatal("closing one physical connection changed the other")
	}
}

func TestResilienceConnectorHandshakeWaitCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFirst()
	var first atomic.Bool
	base := &connectorTestDriver{connect: func(ctx context.Context) error {
		if first.CompareAndSwap(false, true) {
			close(entered)
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err()
	}}
	connector, err := newPrivateConnector("dm://user:private-password@host:5236", base)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	firstContext, cancelFirst := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFirst()
	go func() {
		conn, err := connector.Connect(firstContext)
		if conn != nil {
			_ = conn.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first handshake did not start")
	}

	waiting, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	conn, err := connector.Connect(waiting)
	if conn != nil || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "private-password") {
		t.Fatalf("waiting handshake did not preserve its redacted cancellation: %v", err)
	}
	base.mu.Lock()
	connectCalls := base.connectCalls
	base.mu.Unlock()
	if connectCalls != 1 {
		t.Fatal("a second upstream handshake ran while the first was active")
	}
	releaseFirst()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("first handshake did not finish")
	}
	conn, err = connector.Connect(firstContext)
	if err != nil {
		t.Fatalf("canceled waiter retained the handshake gate: %v", err)
	}
	_ = conn.Close()
}

type connectorTestError struct{ message string }

func (e *connectorTestError) Error() string { return e.message }

func TestConnectorErrorsAreRedactedAndUnwrap(t *testing.T) {
	for _, phase := range []string{"construct_upstream", "connect", "typed_nil_connect"} {
		t.Run(phase, func(t *testing.T) {
			cause := &connectorTestError{message: "driver failure for dm://user:private-password@host:5236"}
			base := &connectorTestDriver{}
			if phase == "construct_upstream" {
				base.connectorErr = cause
			} else {
				base.connectErr = cause
				base.typedNilError = phase == "typed_nil_connect"
			}
			connector, err := newPrivateConnector("dm://user:private-password@host:5236", base)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := connector.Connect(context.Background())
			var actual *connectorTestError
			if conn != nil || err == nil || !errors.Is(err, cause) || !errors.As(err, &actual) || actual != cause || strings.Contains(err.Error(), "private-password") {
				t.Fatalf("public Connect lost the driver cause or exposed credentials: %v", err)
			}
		})
	}
}

func TestConnectorCanceledConnectDoesNotDial(t *testing.T) {
	base := &connectorTestDriver{}
	connector, err := newPrivateConnector("dm://user:private-password@host:5236", base)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn, err := connector.Connect(ctx)
	if conn != nil || !errors.Is(err, context.Canceled) || base.connectorCalls != 0 || base.connectCalls != 0 {
		t.Fatalf("canceled Connect accessed the driver or lost its cause: %v", err)
	}
}

type connectorLegacyTestDriver struct{ openCalls int }

func (d *connectorLegacyTestDriver) Open(string) (driver.Conn, error) {
	d.openCalls++
	return nil, errors.New("legacy Open must not run")
}

func TestConnectorRequiresIndependentDriverConnectors(t *testing.T) {
	base := &connectorLegacyTestDriver{}
	connector, err := newPrivateConnector("dm://user:private-password@host:5236", base)
	if connector != nil || err == nil || base.openCalls != 0 || strings.Contains(err.Error(), "private-password") {
		t.Fatalf("driver without independent connectors was accepted: %v", err)
	}
}

func TestConnectorRejectsInvalidConnectionURLAndSchema(t *testing.T) {
	for _, dsn := range []string{
		"sqlite:///private-password",
		"dm://user:private-password@",
		"dm://%zz",
		"dm://user:private-password@host?schema=bad%20schema",
		"dm://user:private-password@host?schema=bad%27schema",
	} {
		connector, err := NewConnectorContext(context.Background(), dsn)
		if connector != nil || err == nil || strings.Contains(err.Error(), "private-password") || errors.Is(err, ErrNativeUnavailable) {
			t.Fatalf("invalid URL/schema did not fail before native construction: %v", err)
		}
	}
}
