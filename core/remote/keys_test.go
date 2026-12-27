package remote

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/AtDexters-Lab/namek-server/pkg/swtpm"
	"github.com/AtDexters-Lab/namek-server/pkg/tpmdevice"
	"github.com/google/go-tpm/legacy/tpm2"
	"github.com/google/go-tpm/legacy/tpm2/credactivation"
)

func disk(t *testing.T) *keys {
	d, err := newKeys()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(d) // as it is kept on the disk
	d = Disk{}
	json.Unmarshal(b, &d)
	k, err := d.keys()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// seal does what Namek does with a secret for a new device.
func seal(t *testing.T, to, with tpmdevice.Device, secret []byte) []byte {
	der, err := to.EKPublicDER()
	if err != nil {
		t.Fatal(err)
	}
	ek, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatal(err)
	}
	b, err := with.AKPublic()
	if err != nil {
		t.Fatal(err)
	}
	p, err := tpm2.DecodePublic(b)
	if err != nil {
		t.Fatal(err)
	}
	n, err := p.Name()
	if err != nil {
		t.Fatal(err)
	}
	box, seed, err := credactivation.Generate(n.Digest, ek, 16, secret)
	if err != nil {
		t.Fatal(err)
	}
	return append(append(binary.BigEndian.AppendUint16(nil, uint16(len(box))), box...), seed...)
}

// signed takes a statement apart as Namek does, and checks its signature.
func signed(t *testing.T, by tpmdevice.Device, number []byte) (*tpm2.AttestationData, []byte, error) {
	q, err := by.Quote(number)
	if err != nil {
		t.Fatal(err)
	}
	b, err := base64.StdEncoding.DecodeString(q)
	if err != nil {
		t.Fatal(err)
	}
	n := binary.BigEndian.Uint32(b)
	said, rest := b[4:4+n], bytes.NewBuffer(b[4+n:])
	sig, err := tpm2.DecodeSignature(rest)
	if err != nil || rest.Len() > 0 {
		t.Fatalf("%v, %d bytes left", err, rest.Len())
	}
	a, err := tpm2.DecodeAttestationData(said)
	if err != nil {
		t.Fatal(err)
	}
	ak, _ := by.AKPublic()
	p, err := tpm2.DecodePublic(ak)
	if err != nil {
		t.Fatal(err)
	}
	key, err := p.Key()
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(said)
	return a, said, rsa.VerifyPKCS1v15(key.(*rsa.PublicKey), crypto.SHA256, h[:], sig.RSA.Signature)
}

func TestOpensOnlyWhatIsForIt(t *testing.T) {
	k, other := disk(t), disk(t)
	secret := make([]byte, 32)
	rand.Read(secret)
	b := seal(t, k, k, secret)
	if got, err := k.ActivateCredential(b); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("%x %v", got, err)
	}
	if _, err := other.ActivateCredential(b); !errors.Is(err, errSealed) {
		t.Fatalf("another disk opens it: %v", err)
	}
	if _, err := k.ActivateCredential(seal(t, k, other, secret)); !errors.Is(err, errSealed) {
		t.Fatalf("it opens what was meant for another key: %v", err)
	}
	for i := range b {
		x := bytes.Clone(b)
		x[i] ^= 1
		if got, err := k.ActivateCredential(x); err == nil {
			t.Fatalf("byte %d was changed, and it says %x", i, got)
		}
	}
	for n := range len(b) {
		if _, err := k.ActivateCredential(b[:n]); err == nil {
			t.Fatalf("it opens the first %d bytes", n)
		}
	}
}

// Our answers and those of the software TPM that piccolod uses differ in the
// keys, the clock and the maker's number only.
func TestAnswersLikeATPM(t *testing.T) {
	if _, err := exec.LookPath("swtpm_setup"); err != nil {
		t.Skip("needs swtpm")
	}
	dir := t.TempDir()
	p, err := swtpm.Start(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	// Ubuntu does not let everybody stop it with a signal.
	defer exec.Command("swtpm_ioctl", "--unix", filepath.Join(dir, "swtpm-ctrl.sock"), "-s").Run()
	chip, err := tpmdevice.Open(t.Context(), p.Addr(), tpmdevice.WithStateDir(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer chip.Close()
	k := disk(t)
	number := make([]byte, 32)
	rand.Read(number)
	var public [2]tpm2.Public
	var said [2]*tpm2.AttestationData
	var length [2]int
	for i, d := range []tpmdevice.Device{chip, k} {
		b, err := d.AKPublic()
		if err != nil {
			t.Fatal(err)
		}
		if public[i], err = tpm2.DecodePublic(b); err != nil {
			t.Fatal(err)
		}
		public[i].RSAParameters.ModulusRaw = nil
		secret := []byte("a secret of thirty-two bytes ...")
		if got, err := d.ActivateCredential(seal(t, d, d, secret)); err != nil || !bytes.Equal(got, secret) {
			t.Fatalf("%d: %q %v", i, got, err)
		}
		a, raw, err := signed(t, d, number)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		a.QualifiedSigner, a.ClockInfo, a.FirmwareVersion = tpm2.Name{}, tpm2.ClockInfo{}, 0
		said[i], length[i] = a, len(raw)
	}
	if !reflect.DeepEqual(public[0], public[1]) {
		t.Errorf("the keys are of another kind:\n%+v\n%+v", public[0], public[1])
	}
	if !reflect.DeepEqual(said[0], said[1]) || length[0] != length[1] {
		t.Errorf("the statements differ:\n%+v (%d)\n%+v (%d)", said[0], length[0], said[1], length[1])
	}
}

func BenchmarkSign(b *testing.B) {
	d, err := newKeys()
	if err != nil {
		b.Fatal(err)
	}
	k, _ := d.keys()
	for b.Loop() {
		k.Quote(make([]byte, 32))
	}
}

func BenchmarkNewKeys(b *testing.B) {
	for b.Loop() {
		newKeys()
	}
}
