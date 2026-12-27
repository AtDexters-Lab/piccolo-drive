// Package remote makes a disk reachable from anywhere, the way piccolod does it
// for a Piccolo OS machine: it registers with Namek, which gives it a name, and
// keeps a line open to each of our relays. Whoever opens the name reaches a
// relay, and that passes everything on as it is, without being able to read it.
//
// What registers here is the disk, not the box. Its keys are in a file on the
// disk, so it keeps its name in every box, and nothing of it stays behind on
// one.
package remote

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/google/go-tpm/legacy/tpm2"
	"github.com/google/go-tpm/tpmutil"
)

// Disk is what makes a disk itself for Namek. It is kept on the disk.
type Disk struct {
	Opens  []byte   `json:"opens"`            // the key that opens what was sealed for this disk
	Signs  []byte   `json:"signs"`            // the key it signs with
	Device string   `json:"device,omitempty"` // Namek's number for it
	Host   string   `json:"host,omitempty"`   // its name on the internet
	Relays []string `json:"relays,omitempty"`
	Lookup []string `json:"lookup,omitempty"` // servers that say where the internet sees somebody
}

// keys answer Namek in place of a TPM, the chip piccolod uses. Namek wants two
// things from it: to open something sealed for this one device, when it
// registers, and to sign a number Namek has just drawn, each time it asks for
// something. A chip would never give its keys away. These two can be copied by
// whoever holds the disk, but then they have everything on it anyway. Namek
// counts such a device as "unverified", like every machine without a real chip.
type keys struct {
	opens, signs *rsa.PrivateKey
	public       []byte // of the key that signs, as a TPM writes it
	name         *tpm2.Name
}

// What a TPM puts before everything it signs about itself.
const byTPM = 0xff544347

// newKeys takes some seconds on a small box.
func newKeys() (d Disk, err error) {
	for _, to := range []*[]byte{&d.Opens, &d.Signs} {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return d, err
		}
		if *to, err = x509.MarshalPKCS8PrivateKey(k); err != nil {
			return d, err
		}
	}
	return d, nil
}

func (d Disk) keys() (*keys, error) {
	k := &keys{}
	for der, to := range map[*[]byte]**rsa.PrivateKey{&d.Opens: &k.opens, &d.Signs: &k.signs} {
		x, err := x509.ParsePKCS8PrivateKey(*der)
		if err != nil {
			return nil, err
		}
		var ok bool
		if *to, ok = x.(*rsa.PrivateKey); !ok {
			return nil, errors.New("the disk's key is of another kind")
		}
	}
	// The same kind of key piccolod has its TPM make.
	p := tpm2.Public{Type: tpm2.AlgRSA, NameAlg: tpm2.AlgSHA256,
		Attributes: tpm2.FlagFixedTPM | tpm2.FlagFixedParent | tpm2.FlagSensitiveDataOrigin | tpm2.FlagRestricted |
			tpm2.FlagSignerDefault | tpm2.FlagNoDA | tpm2.FlagUserWithAuth,
		RSAParameters: &tpm2.RSAParams{Sign: &tpm2.SigScheme{Alg: tpm2.AlgRSASSA, Hash: tpm2.AlgSHA256}, KeyBits: 2048,
			ModulusRaw: k.signs.N.FillBytes(make([]byte, 256))}}
	var err error
	if k.public, err = p.Encode(); err != nil {
		return nil, err
	}
	n, err := p.Name()
	k.name = &n
	return k, err
}

func (k *keys) EKCertDER() ([]byte, error)   { return nil, nil } // nobody vouches for it
func (k *keys) EKPublicDER() ([]byte, error) { return x509.MarshalPKIXPublicKey(&k.opens.PublicKey) }
func (k *keys) AKPublic() ([]byte, error)    { return bytes.Clone(k.public), nil }
func (k *keys) Close() error                 { return nil }

var errSealed = errors.New("this was not sealed for this disk")

// ActivateCredential opens what Namek has sealed for both keys together: only
// whoever has the first one can open it, and it says which second one is meant.
// The layout is the TPM's ("Credential Protection" in part 1 of its
// specification): a box and a seed, and in the box a seal and the content. The
// seed gives the keys for both.
func (k *keys) ActivateCredential(b []byte) ([]byte, error) {
	var outer, seed, box, seal tpmutil.U16Bytes
	in := bytes.NewBuffer(b)
	err := tpmutil.UnpackBuf(in, &outer, &seed)
	if err == nil {
		err = tpmutil.UnpackBuf(bytes.NewBuffer(outer), &box)
	}
	in = bytes.NewBuffer(box)
	if err == nil {
		err = tpmutil.UnpackBuf(in, &seal)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errSealed, err)
	}
	content := in.Bytes()
	s, err := rsa.DecryptOAEP(sha256.New(), nil, k.opens, seed, []byte("IDENTITY\x00"))
	if err != nil {
		return nil, errSealed
	}
	name, err := k.name.Digest.Encode()
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, tpm2.KDFaHash(crypto.SHA256, s, "INTEGRITY", nil, nil, 256))
	mac.Write(content)
	mac.Write(name)
	if !hmac.Equal(mac.Sum(nil), seal) {
		return nil, errSealed
	}
	c, err := aes.NewCipher(tpm2.KDFaHash(crypto.SHA256, s, "STORAGE", name, nil, 128))
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(content))
	cipher.NewCFBDecrypter(c, make([]byte, aes.BlockSize)).XORKeyStream(out, content)
	var secret tpmutil.U16Bytes
	if err := tpmutil.UnpackBuf(bytes.NewBuffer(out), &secret); err != nil {
		return nil, errSealed
	}
	return secret, nil
}

var started = time.Now()

// Quote signs a number from Namek, as a TPM that was asked about none of its
// registers.
func (k *keys) Quote(number []byte) (string, error) {
	none := sha256.Sum256(nil)
	said, err := tpm2.AttestationData{Magic: byTPM, Type: tpm2.TagAttestQuote, QualifiedSigner: *k.name, ExtraData: number,
		ClockInfo:         tpm2.ClockInfo{Clock: uint64(time.Since(started).Milliseconds()), ResetCount: 1, Safe: 1},
		FirmwareVersion:   1,
		AttestedQuoteInfo: &tpm2.QuoteInfo{PCRSelection: tpm2.PCRSelection{Hash: tpm2.AlgSHA256}, PCRDigest: none[:]},
	}.Encode()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(said)
	sig, err := rsa.SignPKCS1v15(nil, k.signs, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	signed, err := tpm2.Signature{Alg: tpm2.AlgRSASSA, RSA: &tpm2.SignatureRSA{HashAlg: tpm2.AlgSHA256, Signature: sig}}.Encode()
	if err != nil {
		return "", err
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(len(said)))
	return base64.StdEncoding.EncodeToString(append(append(out, said...), signed...)), nil
}

func (k *keys) QuoteOverData(b []byte) (string, error) {
	h := sha256.Sum256(b)
	return k.Quote(h[:])
}
