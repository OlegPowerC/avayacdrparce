package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// The handler prepares its insert before reading the first CDR.
// These tests only send partial lines, so no statements are executed.
type testConnector struct{ driver.Connector }
type testDBConn struct{ driver.Conn }
type testStmt struct{ driver.Stmt }

func (testConnector) Connect(context.Context) (driver.Conn, error) { return testDBConn{}, nil }
func (testDBConn) Prepare(string) (driver.Stmt, error)             { return testStmt{}, nil }
func (testDBConn) Close() error                                    { return nil }
func (testStmt) Close() error                                      { return nil }

type observedConn struct {
	net.Conn
	deadlines int
}

func (c *observedConn) SetDeadline(deadline time.Time) error {
	c.deadlines++
	return c.Conn.SetDeadline(deadline)
}

func TestHandleIdleConnection(t *testing.T) {
	previous := db
	db = sql.OpenDB(testConnector{})
	defer func() {
		db.Close()
		db = previous
	}()

	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
	}{
		{"idle", 50 * time.Millisecond, false},
		{"shutdown", time.Hour, true},
		{"shutdown without timeout", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := NewServer("")
			server.IdleTimeout = tc.timeout
			local, peer := net.Pipe()
			conn := &observedConn{Conn: local}
			server.wg.Add(1)
			go server.handle(ctx, conn)
			defer server.wg.Wait()
			defer peer.Close()

			if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if _, err := peer.Write([]byte("partial")); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				cancel()
			}
			if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("expected server to close the connection, got %v", err)
			}
			if elapsed := time.Since(start); !tc.cancel && elapsed < tc.timeout {
				t.Fatalf("connection closed after %v, before the %v idle timeout", elapsed, tc.timeout)
			}
			server.wg.Wait()
			if !tc.cancel && conn.deadlines < 2 {
				t.Error("deadline was not renewed after receiving data")
			}
			if tc.timeout == 0 && conn.deadlines != 0 {
				t.Error("deadline set with idle timeout disabled")
			}
		})
	}
}

func TestCDRScannerOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Return data and the connection error in the same read.
	input := iotest.DataErrReader(io.MultiReader(
		strings.NewReader("complete\r\npartial"), iotest.ErrReader(net.ErrClosed),
	))
	scanner := newCDRScanner(ctx, input)
	cancel()
	if !scanner.Scan() || scanner.Text() != "complete" {
		t.Fatal("lost the complete record during shutdown")
	}
	if scanner.Scan() {
		t.Fatalf("unexpected partial record: %q", scanner.Text())
	}
}
