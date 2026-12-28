package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
)

// Message Stream Encryption, as other torrent apps use it. It hides the
// protocol from casual inspection; it isn't meant to be strong secrecy.

var (
	msePrime, _ = new(big.Int).SetString("FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9A63A36210000000000090563", 16)
	errMSE      = errors.New("encrypted handshake failed")
)

const (
	msePlain = 1
	mseRC4   = 2
)

func mseHash(parts ...[]byte) []byte {
	h := sha1.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func mseKeys() (priv *big.Int, pub []byte) {
	var b [20]byte
	rand.Read(b[:])
	priv = new(big.Int).SetBytes(b[:])
	return priv, new(big.Int).Exp(big.NewInt(2), priv, msePrime).FillBytes(make([]byte, 96))
}

func mseSecret(priv *big.Int, theirs []byte) ([]byte, error) {
	y := new(big.Int).SetBytes(theirs)
	if y.Cmp(big.NewInt(1)) <= 0 || y.Cmp(new(big.Int).Sub(msePrime, big.NewInt(1))) >= 0 {
		return nil, errMSE
	}
	return y.Exp(y, priv, msePrime).FillBytes(make([]byte, 96)), nil
}

func mseCipher(name string, s, skey []byte) *rc4.Cipher {
	c, _ := rc4.NewCipher(mseHash([]byte(name), s, skey))
	var skip [1024]byte
	c.XORKeyStream(skip[:], skip[:])
	return c
}

func msePad() []byte { b := make([]byte, mrand.IntN(400)); rand.Read(b); return b }

func crypt(c *rc4.Cipher, b []byte) []byte {
	o := make([]byte, len(b))
	c.XORKeyStream(o, b)
	return o
}

// seek reads until mark has gone by, giving up after limit bytes.
func seek(r io.Reader, mark []byte, limit int) error {
	w := make([]byte, len(mark))
	if _, err := io.ReadFull(r, w); err != nil {
		return err
	}
	for n := len(mark); !bytes.Equal(w, mark); n++ {
		if n >= limit {
			return errMSE
		}
		copy(w, w[1:])
		if _, err := io.ReadFull(r, w[len(w)-1:]); err != nil {
			return err
		}
	}
	return nil
}

// mseConn carries on the conversation after the handshake.
type mseConn struct {
	net.Conn
	first    []byte // already received and decrypted
	dec, enc *rc4.Cipher
}

func (c *mseConn) Read(b []byte) (int, error) {
	if len(c.first) > 0 {
		n := copy(b, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	n, err := c.Conn.Read(b)
	if c.dec != nil {
		c.dec.XORKeyStream(b[:n], b[:n])
	}
	return n, err
}

func (c *mseConn) Write(b []byte) (int, error) {
	if c.enc == nil {
		return c.Conn.Write(b)
	}
	return c.Conn.Write(crypt(c.enc, b))
}

// mseDial greets a peer with encryption. first is sent along straight away.
func mseDial(c net.Conn, hash [20]byte, first []byte) (net.Conn, error) {
	priv, pub := mseKeys()
	if _, err := c.Write(append(pub, msePad()...)); err != nil {
		return nil, err
	}
	theirs := make([]byte, 96)
	if _, err := io.ReadFull(c, theirs); err != nil {
		return nil, err
	}
	s, err := mseSecret(priv, theirs)
	if err != nil {
		return nil, err
	}
	enc, dec := mseCipher("keyA", s, hash[:]), mseCipher("keyB", s, hash[:])
	msg := mseHash([]byte("req1"), s)
	x, y := mseHash([]byte("req2"), hash[:]), mseHash([]byte("req3"), s)
	for i := range x {
		msg = append(msg, x[i]^y[i])
	}
	pad := msePad()
	in := make([]byte, 8, 600)
	in = binary.BigEndian.AppendUint32(in, msePlain|mseRC4)
	in = binary.BigEndian.AppendUint16(in, uint16(len(pad)))
	in = append(in, pad...)
	in = binary.BigEndian.AppendUint16(in, uint16(len(first)))
	in = append(in, first...)
	if _, err := c.Write(append(msg, crypt(enc, in)...)); err != nil {
		return nil, err
	}
	// Their answer starts with eight encrypted zeros somewhere after some padding.
	if err := seek(c, crypt(dec, make([]byte, 8)), 512+8); err != nil {
		return nil, err
	}
	h := make([]byte, 6)
	if _, err := io.ReadFull(c, h); err != nil {
		return nil, err
	}
	h = crypt(dec, h)
	n := int(binary.BigEndian.Uint16(h[4:]))
	if n > 512 {
		return nil, errMSE
	}
	skip := make([]byte, n)
	if _, err := io.ReadFull(c, skip); err != nil {
		return nil, err
	}
	crypt(dec, skip)
	switch binary.BigEndian.Uint32(h) {
	case mseRC4:
		return &mseConn{Conn: c, dec: dec, enc: enc}, nil
	case msePlain:
		return c, nil
	}
	return nil, errMSE
}

// mseAccept answers an encrypted greeting whose first bytes are already in start.
// find is given a function that tests whether a torrent is the one being asked for.
func mseAccept(c net.Conn, start []byte, find func(match func([20]byte) bool) ([20]byte, bool)) (net.Conn, error) {
	theirs := make([]byte, 96)
	copy(theirs, start)
	if _, err := io.ReadFull(c, theirs[len(start):]); err != nil {
		return nil, err
	}
	priv, pub := mseKeys()
	s, err := mseSecret(priv, theirs)
	if err != nil {
		return nil, err
	}
	if _, err := c.Write(append(pub, msePad()...)); err != nil {
		return nil, err
	}
	if err := seek(c, mseHash([]byte("req1"), s), 512+20); err != nil {
		return nil, err
	}
	x := make([]byte, 20)
	if _, err := io.ReadFull(c, x); err != nil {
		return nil, err
	}
	y := mseHash([]byte("req3"), s)
	for i := range x {
		x[i] ^= y[i]
	}
	hash, ok := find(func(h [20]byte) bool { return bytes.Equal(x, mseHash([]byte("req2"), h[:])) })
	if !ok {
		return nil, errMSE
	}
	dec, enc := mseCipher("keyA", s, hash[:]), mseCipher("keyB", s, hash[:])
	read := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(c, b)
		return crypt(dec, b), err
	}
	h, err := read(14)
	if err != nil {
		return nil, err
	}
	pad := int(binary.BigEndian.Uint16(h[12:]))
	if !bytes.Equal(h[:8], make([]byte, 8)) || pad > 512 {
		return nil, errMSE
	}
	b, err := read(pad + 2)
	if err != nil {
		return nil, err
	}
	first, err := read(int(binary.BigEndian.Uint16(b[pad:])))
	if err != nil {
		return nil, err
	}
	offer, pick := binary.BigEndian.Uint32(h[8:]), uint32(0)
	if offer&mseRC4 != 0 {
		pick = mseRC4
	} else if offer&msePlain != 0 {
		pick = msePlain
	} else {
		return nil, errMSE
	}
	p := msePad()
	out := binary.BigEndian.AppendUint32(make([]byte, 8, 500), pick)
	out = append(binary.BigEndian.AppendUint16(out, uint16(len(p))), p...)
	if _, err := c.Write(crypt(enc, out)); err != nil {
		return nil, err
	}
	if pick == msePlain {
		return &mseConn{Conn: c, first: first}, nil
	}
	return &mseConn{Conn: c, first: first, dec: dec, enc: enc}, nil
}
