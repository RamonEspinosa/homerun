package service

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/RamonEspinosa/homerun/internal/githubapi"
)

// Right after a start, the network may not be up yet, and a machine without a
// battery for its clock, such as a Raspberry Pi, may live in the past until it
// has reached a time server. Both end by themselves, soon.
const onlineWait = 15 * time.Second

var (
	errOffline = errors.New("GitHub cannot be reached")
	errClock   = errors.New("this machine's clock is wrong")
)

// Online asks GitHub for the time, without a credential. nil means that it
// answered and that the clock here is about right.
func Online(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, githubapi.DefaultBase, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	now := time.Now()
	const wait = "It should be set over the network soon"
	var cert x509.CertificateInvalidError
	if errors.As(err, &cert) && cert.Reason == x509.Expired {
		return fmt.Errorf("%w: it says %s, when GitHub's certificate is not valid. %s", errClock, now.Format("2006-01-02 15:04"), wait)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errOffline, err)
	}
	resp.Body.Close()
	if there, err := http.ParseTime(resp.Header.Get("Date")); err == nil && now.Sub(there).Abs() > githubapi.ClockSlack {
		return fmt.Errorf("%w: it says %s, and GitHub says %s. %s", errClock, now.Format("2006-01-02 15:04"), there.In(now.Location()).Format("2006-01-02 15:04"), wait)
	}
	return nil
}
