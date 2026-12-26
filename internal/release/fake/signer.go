package fake

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"sync"

	"github.com/RamonEspinosa/homerun/internal/release"
)

// Signer signs like `ssh-keygen -Y sign`. It exists only in the memory of a test.
type Signer struct{ private ed25519.PrivateKey }

func NewSigner() Signer {
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic(err)
	}
	return Signer{private}
}

// Owner is the signer whose lists New lets this program take.
var Owner = sync.OnceValue(NewSigner)

func fields(all ...[]byte) []byte {
	var b bytes.Buffer
	for _, f := range all {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(f)))
		b.Write(f)
	}
	return b.Bytes()
}

func (s Signer) public() []byte {
	return fields([]byte("ssh-ed25519"), s.private.Public().(ed25519.PublicKey))
}

// Line is the signer's line in signers.txt.
func (s Signer) Line() string {
	return release.Signer + " ssh-ed25519 " + base64.StdEncoding.EncodeToString(s.public()) + "\n"
}

// Sign returns a signature file for the content.
func (s Signer) Sign(content []byte, namespace string) []byte {
	sum := sha512.Sum512(content)
	about := fields([]byte(namespace), nil, []byte("sha512"))
	made := ed25519.Sign(s.private, append(append([]byte("SSHSIG"), about...), fields(sum[:])...))
	out := append([]byte("SSHSIG\x00\x00\x00\x01"), fields(s.public())...)
	out = append(append(out, about...), fields(fields([]byte("ssh-ed25519"), made))...)
	return pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: out})
}
