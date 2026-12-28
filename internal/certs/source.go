// Package certs loads the certificates the server presents and the CAs it
// trusts, and keeps both current: a file that changes is read again, and the
// handshakes that follow use what it holds, so a certificate is renewed
// without a restart (ADR 0022).
//
// A Source holds the files of one block of the configuration. Its owner calls
// Reload every few seconds. Files that cannot be used, because one is missing
// or half written or the key belongs to another certificate, change nothing:
// the server goes on with what it has, and says so in its log and in
// codeq_tls_reloads_total.
package certs

import (
	"crypto/x509"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

const (
	// PollInterval is how often the owner of a Source is meant to call Reload.
	// Looking at the files works wherever they come from: a mounted secret, a
	// certificate manager or a copy by hand.
	PollInterval = 5 * time.Second

	// maxNotice is how long before a certificate expires the log says so. One
	// that is valid for a short time is due when a tenth of it is left, so one
	// that is renewed in time is never announced.
	maxNotice   = 14 * 24 * time.Hour
	noticeShare = 10
	// remindEvery is how often the log repeats it.
	remindEvery = 6 * time.Hour
)

// Source holds what was last read from the files and could be used. It is
// safe for concurrent use.
type Source struct {
	files   Files
	logger  *slog.Logger
	now     func() time.Time
	current atomic.Pointer[content]

	// mu guards what follows, which only Reload needs.
	mu sync.Mutex
	// refused is the last state of the files that could not be used, nil
	// once they can be. The log says it once and not at every look.
	refused *sums
	// reminded is when the log last said that a file expires.
	reminded map[notice]time.Time
}

// notice is something the log says about the certificates of a file.
type notice struct {
	setting string
	expired bool
}

// Open reads the files. It fails when they cannot be used, with one
// exception: a certificate that is out of its time is loaded and logged,
// because refusing to start would not make it valid, and a new one is picked
// up as soon as it is there.
func Open(files Files, logger *slog.Logger) (*Source, error) {
	return open(files, logger, time.Now)
}

func open(files Files, logger *slog.Logger, now func() time.Time) (*Source, error) {
	c, err := read(files)
	if err != nil {
		return nil, err
	}
	if err := c.checkNow(files, now()); err != nil && !IsExpired(err) {
		return nil, err
	}
	s := &Source{files: files, logger: logger, now: now, reminded: make(map[notice]time.Time)}
	s.use(c, "certificate files loaded", "codeq_certificate_loaded")
	s.remind(now())
	return s, nil
}

// Reload reads the files again. What changed is used from the next handshake
// on; connections that are open stay as they are.
func (s *Source) Reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	next, err := read(s.files)
	unchanged := err == nil && next.sums == s.current.Load().sums
	if err == nil && !unchanged {
		err = next.checkNow(s.files, now)
	}
	switch {
	case err != nil:
		s.refuse(next, err)
	case unchanged:
		s.refused = nil
	default:
		s.adopt(next)
	}
	s.remind(now)
}

func (s *Source) adopt(next *content) {
	s.use(next, "certificate files reloaded", "codeq_certificate_reloaded")
	s.refused = nil
	clear(s.reminded)
	metrics.TLSReloadsTotal.WithLabelValues(s.files.Setting, "ok").Inc()
}

func (s *Source) refuse(next *content, err error) {
	metrics.TLSReloadsTotal.WithLabelValues(s.files.Setting, "failed").Inc()
	if s.refused != nil && *s.refused == next.sums {
		return
	}
	s.refused = &next.sums
	s.logger.Error("certificate files changed and cannot be used; the server goes on with what it read before",
		"event", "codeq_certificate_reload_failed", "setting", s.files.Setting, "err", err)
}

// use makes c what the handshakes from now on take, and says so.
func (s *Source) use(c *content, message, event string) {
	s.current.Store(c)
	for setting, first := range s.expiries() {
		metrics.TLSCertificateExpiry.WithLabelValues(setting).Set(float64(first.NotAfter.Unix()))
	}
	attrs := []any{"event", event, "setting", s.files.Setting}
	if len(c.chain) > 0 {
		attrs = append(attrs, about(c.chain[0])...)
	}
	s.logger.Info(message, attrs...)
}

// expiries returns, for the setting of each file in use, the certificate in it
// that expires first.
func (s *Source) expiries() map[string]*x509.Certificate {
	c := s.current.Load()
	expiries := make(map[string]*x509.Certificate, 2)
	if len(c.chain) > 0 {
		expiries[s.files.certSetting()] = expiresFirst(c.chain)
	}
	if len(c.cas) > 0 {
		expiries[s.files.caSetting()] = expiresFirst(c.cas)
	}
	return expiries
}

func expiresFirst(certificates []*x509.Certificate) *x509.Certificate {
	first := certificates[0]
	for _, certificate := range certificates[1:] {
		if certificate.NotAfter.Before(first.NotAfter) {
			first = certificate
		}
	}
	return first
}

// remind logs which certificates in use expire soon or have expired, and
// repeats it until a new one takes their place.
func (s *Source) remind(now time.Time) {
	for setting, certificate := range s.expiries() {
		left := certificate.NotAfter.Sub(now)
		if left > min(certificate.NotAfter.Sub(certificate.NotBefore)/noticeShare, maxNotice) {
			continue
		}
		due := notice{setting: setting, expired: left < 0}
		if last, said := s.reminded[due]; said && now.Sub(last) < remindEvery {
			continue
		}
		s.reminded[due] = now
		attrs := append([]any{"setting", setting}, about(certificate)...)
		if due.expired {
			s.logger.Error("a certificate in use has expired; connections that need it fail until its file holds a valid one",
				append(attrs, "event", "codeq_certificate_expired")...)
			continue
		}
		s.logger.Warn("a certificate in use expires soon", append(attrs, "event", "codeq_certificate_expires_soon")...)
	}
}

// about returns what the log says of a certificate. The serial number is in
// hexadecimal, which is how openssl and the CAs write it.
func about(certificate *x509.Certificate) []any {
	return []any{"subject", certificate.Subject.String(), "serial", certificate.SerialNumber.Text(16), "notAfter", certificate.NotAfter}
}
