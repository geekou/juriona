package httpapi

import (
	"bufio"

	"crypto/tls"
	"net"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
)

func isNetEaseIMAP(host string) bool {
	switch host {
	case "imap.163.com", "imap.126.com", "imap.yeah.net":
		return true
	}
	return false
}

type inboxClient struct {
	*imapclient.Client
	wire *inboxConn
}

func dialMailInbox(addr string) (*inboxClient, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{ServerName: host})
	if err != nil {
		return nil, err
	}
	return newInboxClient(conn, host), nil
}

func newInboxClient(conn net.Conn, host string) *inboxClient {
	wire := &inboxConn{Conn: conn, reader: bufio.NewReaderSize(conn, 16<<10)}
	wire.passThrough.Store(!isNetEaseIMAP(host))
	return &inboxClient{Client: imapclient.New(wire, nil), wire: wire}
}

// go-imap v2.0.0-beta.10 calls ExpectNIL before decoding a list in readID.
// Translate only Coremail's optional server metadata to the RFC 2971 NIL
// form. Authentication, tagged completion/errors and mailbox data must pass
// through unchanged. Remove this adapter when upgrading to a fixed decoder.
var serverIDList = regexp.MustCompile(`(?i)^\* ID \((?:"(?:[^"\\\r\n]|\\.)*" (?:"(?:[^"\\\r\n]|\\.)*"|NIL) ?)*\)\r\n$`)

type inboxConn struct {
	net.Conn
	reader                *bufio.Reader
	expectID, passThrough atomic.Bool
	pending               []byte
}

func (c *inboxConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 {
		if c.passThrough.Load() {
			return c.reader.Read(p)
		}
		line, err := c.reader.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		if c.expectID.Load() && serverIDList.Match(line) {
			line = []byte("* ID NIL\r\n")
			c.expectID.Store(false)
		}
		c.pending = line
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}
