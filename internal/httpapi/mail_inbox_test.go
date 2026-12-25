package httpapi

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestSelectReadOnlyInbox(t *testing.T) {
	for _, tc := range []struct {
		host               string
		supportsID, wantID bool
	}{
		{"imap.163.com", true, true}, {"imap.126.com", true, true}, {"imap.yeah.net", true, true}, {"imap.163.com", false, false}, {"imap.qq.com", true, false},
	} {
		t.Run(fmt.Sprintf("%s/ID=%t", tc.host, tc.supportsID), func(t *testing.T) {
			local, server := net.Pipe()
			defer server.Close()
			_ = server.SetDeadline(time.Now().Add(5 * time.Second))
			client := newInboxClient(local, tc.host)
			defer client.Close()
			result := make(chan error, 1)
			go func() {
				if err := client.Login("test@example.org", "test-only").Wait(); err != nil {
					result <- err
					return
				}
				_, err := selectReadOnlyInbox(client, net.JoinHostPort(tc.host, "993"))
				result <- err
			}()
			// The server advertises ID only when asked after login.
			fmt.Fprint(server, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
			reader := bufio.NewReader(server)
			loggedIn, identified := false, false
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				fields := strings.Fields(line)
				if len(fields) < 2 {
					t.Fatal("invalid IMAP command")
				}
				tag := fields[0]
				switch fields[1] {
				case "LOGIN":
					loggedIn = true
				case "CAPABILITY":
					caps := "IMAP4rev1"
					if loggedIn && tc.supportsID {
						caps += " ID"
					}
					fmt.Fprintf(server, "* CAPABILITY %s\r\n", caps)
				case "ID":
					if !loggedIn || !tc.wantID || identified || !strings.Contains(line, "Juriona") || strings.Contains(line, "test@example.org") || strings.Contains(line, "test-only") {
						t.Fatal("unexpected client identification")
					}
					identified = true
					if tc.host == "imap.163.com" {
						// Coremail returns a list, not the optional NIL response. Fragment
						// it to exercise reads across transport boundaries.
						fmt.Fprint(server, "* I")
						fmt.Fprint(server, "D (\"name\" \"Coremail Imap\" \"vendor\" \"Mailtech\" \"TransID\" \"example\")\r\n")
					} else {
						fmt.Fprint(server, "* ID NIL\r\n")
					}
				case "EXAMINE":
					if !loggedIn || identified != tc.wantID || !strings.Contains(line, "INBOX") {
						t.Fatal("wrong inbox selection sequence")
					}
					fmt.Fprintf(server, "* 0 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", tag)
					select {
					case err := <-result:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("select timed out")
					}
					return
				default:
					t.Fatalf("unexpected IMAP command %s", fields[1])
				}
				fmt.Fprintf(server, "%s OK done\r\n", tag)
			}
		})
	}
}
