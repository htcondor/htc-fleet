package pkgrepo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
)

// signatureType is the armor type of a signature.
const signatureType = "PGP SIGNATURE"

// SignToo adds a signature of the key over the same bytes as the release's
// signatures: in InRelease and Release.gpg, beside the release's signature
// in one block; in repomd.xml.asc, in a block after the release's, which
// stays first. Each file is checked against the key and against the release
// keys before it is used.
func (x *Index) SignToo(k *Key) error {
	if x.Has(builds.RPM) {
		repomd := x.files[repomdFile]
		sig, err := k.SignDetached(repomd)
		if err != nil {
			return err
		}
		out := bytes.Clone(x.files[repomdSigFile])
		if !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, '\n')
		}
		out = append(out, sig...)
		if err := checkBoth(k, x.keyring, func(ring openpgp.EntityList, release bool) error {
			if release { // in the first block, which is all that some dnf read
				_, err := openpgp.CheckArmoredDetachedSignature(ring, bytes.NewReader(repomd), bytes.NewReader(out), nil)
				return err
			}
			return checkAnyBlock(ring, repomd, out)
		}); err != nil {
			return fmt.Errorf("repomd.xml.asc: %w", err)
		}
		x.files[repomdSigFile] = out
	}
	if x.Has(builds.Deb) {
		rel := x.files[releaseFile]
		sig, err := k.signature(rel, false)
		if err != nil {
			return err
		}
		detached, err := addSignature(x.files[releaseSig], sig)
		if err != nil {
			return fmt.Errorf("deb/Release.gpg: %w", err)
		}
		if err := checkBoth(k, x.keyring, func(ring openpgp.EntityList, _ bool) error {
			_, err := openpgp.CheckArmoredDetachedSignature(ring, bytes.NewReader(rel), bytes.NewReader(detached), nil)
			return err
		}); err != nil {
			return fmt.Errorf("deb/Release.gpg: %w", err)
		}
		inline, err := k.signInRelease(x.files[inRelease])
		if err != nil {
			return fmt.Errorf("deb/InRelease: %w", err)
		}
		if err := checkBoth(k, x.keyring, func(ring openpgp.EntityList, _ bool) error {
			b, _ := clearsign.Decode(inline)
			if b == nil || !sameText(b.Plaintext, rel) {
				return errors.New("it does not hold Release")
			}
			_, err := b.VerifySignature(ring, nil)
			return err
		}); err != nil {
			return fmt.Errorf("deb/InRelease: %w", err)
		}
		x.files[releaseSig], x.files[inRelease] = detached, inline
	}
	return nil
}

// checkBoth runs check with the key alone and with the release keys alone.
func checkBoth(k *Key, release openpgp.EntityList, check func(ring openpgp.EntityList, release bool) error) error {
	if err := check(openpgp.EntityList{k.Entity()}, false); err != nil {
		return fmt.Errorf("the service's key: %w", err)
	}
	if err := check(release, true); err != nil {
		return fmt.Errorf("the release keys: %w", err)
	}
	return nil
}

// checkAnyBlock checks data against the armored blocks of signatures in
// sigs, one after the other, and succeeds if one holds a signature of a key
// of ring.
func checkAnyBlock(ring openpgp.EntityList, data, sigs []byte) error {
	var errs []error
	for _, b := range armoredBlocks(sigs) {
		_, err := openpgp.CheckArmoredDetachedSignature(ring, bytes.NewReader(data), bytes.NewReader(b), nil)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return errors.New("there is no block of signatures")
	}
	return errors.Join(errs...)
}

// armoredBlocks splits data into its armored blocks.
func armoredBlocks(data []byte) [][]byte {
	const begin = "-----BEGIN "
	var out [][]byte
	s := string(data)
	for {
		i := strings.Index(s, begin)
		if i < 0 {
			return out
		}
		s = s[i:]
		j := strings.Index(s[len(begin):], begin)
		if j < 0 {
			return append(out, []byte(s))
		}
		out = append(out, []byte(s[:len(begin)+j]))
		s = s[len(begin)+j:]
	}
}

// readArmored returns the binary signatures of an armored block of them.
func readArmored(block []byte) ([]byte, error) {
	b, err := armor.Decode(bytes.NewReader(block))
	if err != nil {
		return nil, err
	}
	if b.Type != signatureType {
		return nil, fmt.Errorf("a block of %s, not of signatures", b.Type)
	}
	return io.ReadAll(b.Body)
}

// addSignature adds the binary signature sig to the armored block of
// signatures in armored, as one block.
func addSignature(armored, sig []byte) ([]byte, error) {
	body, err := readArmored(armored)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	w, err := armor.Encode(&b, signatureType, nil)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(append(body, sig...)); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// signature returns the key's binary signature of data, of text or binary
// data.
func (k *Key) signature(data []byte, text bool) ([]byte, error) {
	var b bytes.Buffer
	sign := openpgp.DetachSign
	if text {
		sign = openpgp.DetachSignText
	}
	if err := sign(&b, k.entity, bytes.NewReader(data), signingConfig(time.Now())); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// signInRelease returns InRelease with the key's signature of its text
// beside the release's, in one block. The text and its header stay as they
// are, but for the key's hash, which is added to the Hash header if that
// lacks it.
func (k *Key) signInRelease(inline []byte) ([]byte, error) {
	b, _ := clearsign.Decode(inline)
	if b == nil {
		return nil, errors.New("it is not signed in the clear")
	}
	const sigStart = "\n-----BEGIN PGP SIGNATURE-----"
	i := bytes.LastIndex(inline, []byte(sigStart))
	if i < 0 {
		return nil, errors.New("it has no signature")
	}
	head, armored := inline[:i+1], inline[i+1:]
	sig, err := k.signature(b.Plaintext, true)
	if err != nil {
		return nil, err
	}
	combined, err := addSignature(armored, sig)
	if err != nil {
		return nil, err
	}
	head = withHash(head, signingHash)
	return append(bytes.Clone(head), combined...), nil
}

// signingHash is the name of the hash that the key signs with, as the Hash
// header of a message signed in the clear writes it.
const signingHash = "SHA512"

// withHash adds a hash to the Hash header of a message signed in the clear,
// if it has one that lacks it.
func withHash(head []byte, hash string) []byte {
	lines := strings.SplitAfter(string(head), "\n")
	for i, line := range lines {
		if i == 0 {
			continue // -----BEGIN PGP SIGNED MESSAGE-----
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		v, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "Hash: ")
		if !ok {
			continue
		}
		for h := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(h), hash) {
				return head
			}
		}
		lines[i] = "Hash: " + v + "," + hash + "\n"
		return []byte(strings.Join(lines, ""))
	}
	return head
}
