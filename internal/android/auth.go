package android

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/narasaka/universal-clipboard/internal/config"
)

var errTrust = errors.New("Android authorization required. Start the adb server used for pairing or stop UClip and run uclip setup --android over USB with the server off")

func keyPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "android.key")
}

// HasDirectKey reports whether direct USB setup created a UClip identity.
// Only the phone can confirm whether it still trusts that identity.
func HasDirectKey() bool {
	st, err := os.Stat(keyPath())
	return err == nil && st.Mode().IsRegular()
}

// Keep UClip's identity separate from Android Studio and platform-tools.
// Only interactive USB setup can create a key or request phone approval.
func hostKey(pair bool) (*rsa.PrivateKey, error) {
	path := keyPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !pair {
			return nil, errTrust
		}
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		f, err := os.CreateTemp(filepath.Dir(path), ".android-key-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(x509.MarshalPKCS1PrivateKey(key))
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err := os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
			return hostKey(false)
		} else if err != nil {
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKCS1PrivateKey(data)
	if err != nil || key.N.BitLen() != 2048 {
		return nil, errors.New("invalid UClip Android key")
	}
	return key, nil
}

// Android's RSAPublicKey format stores the modulus, Montgomery factor and
// R squared as little-endian words (AOSP libcrypto_utils/android_pubkey).
func publicKey(k *rsa.PublicKey) []byte {
	buf := make([]byte, 524)
	le := binary.LittleEndian
	le.PutUint32(buf, 64)
	mod := new(big.Int).Lsh(big.NewInt(1), 32)
	inv := new(big.Int).ModInverse(k.N, mod)
	le.PutUint32(buf[4:], -uint32(inv.Uint64()))
	k.N.FillBytes(buf[8:264])
	slices.Reverse(buf[8:264])
	rr := new(big.Int).Lsh(big.NewInt(1), 4096)
	rr.Mod(rr, k.N).FillBytes(buf[264:520])
	slices.Reverse(buf[264:520])
	le.PutUint32(buf[520:], uint32(k.E))
	return []byte(base64.StdEncoding.EncodeToString(buf) + " uclip@" + runtime.GOOS + "\x00")
}

func (d *direct) authorize(p packet, pair bool) (packet, error) {
	if p.a != 1 || len(p.data) != 20 {
		return packet{}, errors.New("invalid Android authorization request")
	}
	key, err := hostKey(pair)
	if err != nil {
		return packet{}, err
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, p.data)
	if err != nil {
		return packet{}, err
	}
	if err := d.send("AUTH", 2, 0, sig); err != nil {
		return packet{}, err
	}
	p, err = d.greeting()
	if err != nil || p.command != "AUTH" {
		return p, err
	}
	if !pair {
		return packet{}, errTrust
	}
	fmt.Fprintln(os.Stderr, "Unlock the phone and approve USB debugging for UClip.")
	if err := d.send("AUTH", 3, 0, publicKey(&key.PublicKey)); err != nil {
		return packet{}, err
	}
	return d.greeting()
}
