package embed

import (
	"crypto/tls"
	"net"
	"testing"
)

func TestUnwrapTLSConn(t *testing.T) {
	if _, ok := unwrapTLSConn(nil); ok {
		t.Fatal("unwrapTLSConn(nil) = true, want false")
	}

	var typedNil *tls.Conn
	if _, ok := unwrapTLSConn(typedNil); ok {
		t.Fatal("unwrapTLSConn(typed nil) = true, want false")
	}

	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = serverSide.Close()
	})
	tlsConn := tls.Client(clientSide, &tls.Config{InsecureSkipVerify: true})

	type wrappedConn struct{ net.Conn }
	got, ok := unwrapTLSConn(wrappedConn{Conn: wrappedConn{Conn: tlsConn}})
	if !ok || got != tlsConn {
		t.Fatalf("unwrapTLSConn(nested wrapper) = %v, %v; want original tls.Conn", got, ok)
	}

	type cyclicConn struct {
		net.Conn
		Self *cyclicConn
	}
	cyclic := &cyclicConn{}
	cyclic.Self = cyclic
	if _, ok := unwrapTLSConn(cyclic); ok {
		t.Fatal("unwrapTLSConn(cyclic) = true, want false")
	}
}
