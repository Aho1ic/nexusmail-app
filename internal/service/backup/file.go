package backup

import (
	"bytes"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
)

// A backup is one line that says what it is, a salt, and the contents sealed with AES-256-GCM under a key that Argon2id makes
// from the passphrase. The line's number stands for all of it: other costs or another cipher get another number, so nothing
// in a file tells this server how much memory to spend on it.
const (
	magic      = "NEXUSMAIL BACKUP 1\n"
	magicStart = "NEXUSMAIL BACKUP "
	saltLength = 16

	kdfMemory  = 64 << 10 // KiB
	kdfPasses  = 3
	kdfThreads = 1

	// MinPassphrase is in characters. Whoever gets the file can guess for as long as they like.
	MinPassphrase = 10
	maxPassphrase = 1024
	// MaxFile is far above what the limits below allow to be in one.
	MaxFile = 8 << 20
)

var (
	// ErrNotBackup is a file that is something else.
	ErrNotBackup = errors.New("this is not a NexusMail backup")
	// ErrNewer is a backup of a later version than this server knows.
	ErrNewer = errors.New("this backup was made by a newer version")
	// ErrPassphrase is a wrong passphrase, or a file that was changed or cut off: the cipher cannot tell them apart.
	ErrPassphrase = errors.New("the passphrase is wrong or the file is damaged")
)

// deriving holds the key derivation to one at a time: each takes 64 MiB.
var deriving sync.Mutex

func boxFor(passphrase string, salt []byte) (*cryptobox.Box, error) {
	deriving.Lock()
	defer deriving.Unlock()
	return cryptobox.New(argon2.IDKey([]byte(passphrase), salt, kdfPasses, kdfMemory, kdfThreads, 32))
}

func seal(passphrase string, contents []byte) ([]byte, error) {
	if utf8.RuneCountInString(passphrase) < MinPassphrase || len(passphrase) > maxPassphrase {
		return nil, ports.Invalidf("the passphrase needs at least %d characters", MinPassphrase)
	}
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	box, err := boxFor(passphrase, salt)
	if err != nil {
		return nil, err
	}
	sealed, err := box.Seal(contents)
	if err != nil {
		return nil, err
	}
	return slices.Concat([]byte(magic), salt, sealed), nil
}

func open(passphrase string, file []byte) ([]byte, error) {
	rest, ours := bytes.CutPrefix(file, []byte(magic))
	if !ours {
		if bytes.HasPrefix(file, []byte(magicStart)) {
			return nil, ErrNewer
		}
		return nil, ErrNotBackup
	}
	if len(rest) <= saltLength || len(file) > MaxFile || len(passphrase) > maxPassphrase {
		return nil, ErrPassphrase
	}
	box, err := boxFor(passphrase, rest[:saltLength])
	if err != nil {
		return nil, err
	}
	contents, err := box.Open(rest[saltLength:])
	if err != nil {
		return nil, ErrPassphrase
	}
	return contents, nil
}
