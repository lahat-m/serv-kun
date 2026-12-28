// Package healthcheck polls an HTTP endpoint until it reports healthy or a
// deadline passes — used to confirm a deploy actually came up before we
// consider it successful.
package healthcheck

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"
)

// WaitHealthy polls url (expects HTTP 200, e.g. Spring's /actuator/health)
// every interval until it succeeds or timeout elapses.
func WaitHealthy(url string, timeout, interval time.Duration) error {
	return waitHealthy(&http.Client{Timeout: 5 * time.Second}, url, timeout, interval)
}

// WaitHealthyAt is WaitHealthy with every connection made to addr (host:port)
// rather than to where url's host resolves: the request, its Host header and
// the TLS name it checks are url's as ever. It asks a server DNS doesn't
// point at yet.
func WaitHealthyAt(url, addr string, timeout, interval time.Duration) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}
	defer tr.CloseIdleConnections()
	return waitHealthy(&http.Client{Timeout: 5 * time.Second, Transport: tr}, url, timeout, interval)
}

func waitHealthy(client *http.Client, url string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error

	// Always attempt at least once, so a zero or already-elapsed timeout
	// still produces a real result rather than an error wrapping nil.
	for {
		resp, err := client.Get(url)
		if err != nil {
			lastErr = err
		} else {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
		}

		if !time.Now().Add(interval).Before(deadline) {
			break
		}
		time.Sleep(interval)
	}

	return fmt.Errorf("timed out after %s waiting for %s to become healthy: %w", timeout, url, lastErr)
}
