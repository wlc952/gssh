package ssh

import (
	"context"

	"golang.org/x/crypto/ssh"
)

// OpenSession lets a caller cancel a blocked channel open. Give ownership of a late
// channel to the opener so it can never start a command after cancellation.
func OpenSession(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	type result struct {
		s   *ssh.Session
		err error
	}
	ready := make(chan result)
	go func() {
		s, err := client.NewSession()
		select {
		case ready <- result{s, err}:
		case <-ctx.Done():
			if s != nil {
				_ = s.Close()
			}
		}
	}()
	select {
	case r := <-ready:
		return r.s, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
