package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
)

// SignaturePath is the signature of the index, over its exact bytes. It is what
// `ssh-keygen -Y sign` writes, so that the owner needs no program of ours for it.
const SignaturePath = IndexPath + ".sig"

// Namespace is part of what is signed, so that a signature that the owner made
// for anything else is never one for an index. Signer is the name in signers.txt.
const (
	Namespace = "homerun-index-v1"
	Signer    = "homerun-release"
)

// Signers is who may sign, in the format of OpenSSH's "allowed signers". Tests
// replace it.
//
//go:embed signers.txt
var Signers string

// ErrUntrusted means that the list of releases must not be used: it is not
// signed, too old, or older than one that this machine has seen.
var ErrUntrusted = errors.New("the list of releases was refused, and nothing was installed from it")

const algorithm = "ssh-ed25519"

// A signer's line, exactly as release/sign.sh writes it: the start of the key is its
// kind and its length. mostSigners is far more than a few lines and comments need.
var signerLine = regexp.MustCompile("^" + Signer + " " + algorithm + " (AAAAC3NzaC1lZDI1NTE5AAAAI[A-P][A-Za-z0-9+/]{42})$")

const mostSigners = 16 << 10

// field is a string as SSH writes it: its length, then its bytes.
func field(s string) string {
	return string(binary.BigEndian.AppendUint32(nil, uint32(len(s)))) + s
}

// signers returns the public parts, as SSH writes them. One bad line spoils the
// whole file: guessing what was meant could trust the wrong one. Nor is anything
// taken that a person could overlook, such as other blanks or a hidden character:
// release/sign.sh shows the owner these lines, by the same rules.
func signers() ([]string, error) {
	if len(Signers) > mostSigners {
		return nil, errors.New("signers.txt is too large")
	}
	var all []string
	for line := range strings.SplitSeq(Signers, "\n") {
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' || r > '~' }) {
			return nil, errors.New("signers.txt has a character that does not belong there")
		}
		if line == "" || line[0] == '#' {
			continue
		}
		f := signerLine.FindStringSubmatch(line)
		if f == nil {
			return nil, fmt.Errorf("signers.txt has a line that is not \"%s %s ...\"", Signer, algorithm)
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(f[1])
		if start := field(algorithm) + "\x00\x00\x00\x20"; err != nil || len(raw) != len(start)+ed25519.PublicKeySize || !strings.HasPrefix(string(raw), start) {
			return nil, errors.New("signers.txt has a damaged line")
		}
		all = append(all, string(raw))
	}
	return all, nil
}

// name is what `ssh-keygen -l` shows for a signer.
func name(signer string) string {
	sum := sha256.Sum256([]byte(signer))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Trusted reports whether this program takes lists from the signer with a name.
func Trusted(signer string) bool {
	all, err := signers()
	return err == nil && slices.ContainsFunc(all, func(s string) bool { return name(s) == signer })
}

// verify returns the name of the signer that made the signature. The format is
// OpenSSH's PROTOCOL.sshsig. Everything in it but the last 64 bytes is known
// beforehand, so it is compared and not parsed.
func verify(raw, signature []byte) (string, error) {
	all, err := signers()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUntrusted, err)
	}
	if len(signature) == 0 {
		return "", fmt.Errorf("%w: it is not signed", ErrUntrusted)
	}
	var block *pem.Block
	var rest []byte
	if len(signature) <= 4096 {
		block, rest = pem.Decode(signature)
	}
	if block == nil || block.Type != "SSH SIGNATURE" || len(block.Headers) > 0 || len(rest) > 0 {
		return "", fmt.Errorf("%w: its signature is damaged", ErrUntrusted)
	}
	sum := sha512.Sum512(raw)
	about := field(Namespace) + field("") + field("sha512")
	message := []byte("SSHSIG" + about + field(string(sum[:])))
	for _, s := range all {
		made := block.Bytes
		start := "SSHSIG\x00\x00\x00\x01" + field(s) + about
		inner := field(algorithm) + "\x00\x00\x00\x40"
		start += string(binary.BigEndian.AppendUint32(nil, uint32(len(inner)+ed25519.SignatureSize))) + inner
		if len(made) == len(start)+ed25519.SignatureSize && strings.HasPrefix(string(made), start) &&
			ed25519.Verify(ed25519.PublicKey(s[len(s)-ed25519.PublicKeySize:]), message, made[len(start):]) {
			return name(s), nil
		}
	}
	return "", fmt.Errorf("%w: no signer that this version of %s knows has signed exactly this list", ErrUntrusted, app.Name)
}

// ErrExpired is also wrapped if the only thing wrong with a list is its age.
var ErrExpired = errors.New("the list of releases has expired")

type expired struct{ error }

func (e expired) Unwrap() error      { return e.error }
func (expired) Is(target error) bool { return target == ErrExpired }

// Read checks the signature of an index before anything else, then reads it.
func Read(raw, signature []byte, now time.Time) (Index, error) {
	signer, err := verify(raw, signature)
	if err != nil {
		return Index{}, err
	}
	x, err := Parse(raw)
	if err != nil {
		return Index{}, err
	}
	if end := time.Unix(x.Expires, 0); !now.Before(end) {
		return Index{}, expired{fmt.Errorf("%w: it was valid until %s. Either no release was made since, or somebody keeps newer ones from this machine. If this machine's clock is wrong, correct that first", ErrUntrusted, end.Format("2 January 2006"))}
	}
	sum := sha256.Sum256(raw)
	x.Signer, x.Sum = signer, hex.EncodeToString(sum[:])
	return x, nil
}
