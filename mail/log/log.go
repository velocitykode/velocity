// Package log is the mail driver for development: it writes each message to
// a file in Config.Dir, which a mail app opens as it would arrive, and sends
// nothing.
//
//	import _ "go.vel.build/velocity/mail/log"
//
//	MAIL_DRIVER=log
//	MAIL_DIR=storage/mail
//
// A file is named by the message's Date and Message-ID, such as
// 20261226-150405-welcome-42@shop.example.eml, mode 0600 in a folder of mode
// 0700: it holds addresses and links. The mail package's log line names the
// file; it holds no address.
package log

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	netmail "net/mail"
	"os"
	"path/filepath"
	"strings"

	"go.vel.build/velocity/mail"
)

// init registers the driver.
func init() { mail.Register(driver{}) }

// driver opens a store that writes to Config.Dir.
type driver struct{}

// Name returns log.
func (driver) Name() string { return "log" }

// Open makes Config.Dir when it is missing and returns a store that writes
// into it.
func (driver) Open(_ context.Context, cfg mail.Config) (mail.Store, error) {
	if cfg.Dir == "" {
		return nil, errors.New("Dir is empty")
	}

	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(cfg.Dir)
	if err != nil {
		return nil, err
	}

	return &store{dir: cfg.Dir, root: root}, nil
}

// store writes each message to a file under root.
type store struct {
	// dir is the folder as configured, for the paths File returns.
	dir string
	// root is the folder, which no file name leaves.
	root *os.Root
}

// Send writes data to its file. The same message twice is one file, also
// when both are sent at once.
func (s *store) Send(_ context.Context, _ mail.Envelope, data []byte) error {
	// Write it under a name of its own: on macOS two writes that make one
	// file at once can fail.
	tmp := "." + rand.Text() + ".tmp"
	err := s.root.WriteFile(tmp, data, 0o600)

	// Move it into place in one step, or remove it.
	if err == nil {
		err = s.root.Rename(tmp, name(data))
	}

	if err != nil {
		s.root.Remove(tmp)
		return fmt.Errorf("mail/log: %w", err)
	}

	return nil
}

// File returns the path Send writes data to.
func (s *store) File(data []byte) string { return filepath.Join(s.dir, name(data)) }

// Close closes the folder.
func (s *store) Close() error { return s.root.Close() }

// maxStem is the most of the Message-ID a file name keeps.
const maxStem = 120

// name returns the file name for data: its Date, then its Message-ID with
// every byte but letters, digits and . _ - @ made _.
func name(data []byte) string {
	// Read the two fields; a message without them still gets a name.
	date, id := "00000000-000000", "no-id"
	if m, err := netmail.ReadMessage(bytes.NewReader(data)); err == nil {
		if t, err := m.Header.Date(); err == nil {
			date = t.Format("20060102-150405")
		}

		if v := strings.Trim(m.Header.Get("Message-ID"), "<>"); v != "" {
			id = v
		}
	}

	// Keep the id safe as a file name.
	safe := strings.Map(func(r rune) rune {
		if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("._-@", r) {
			return r
		}

		return '_'
	}, id)

	return date + "-" + safe[:min(len(safe), maxStem)] + ".eml"
}
