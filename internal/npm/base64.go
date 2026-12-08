package npm

import (
	"errors"
	"io"
)

// errNotBase64: the text is not base64 by the rules of Java's MIME decoder.
var errNotBase64 = errors.New("npm: not base64")

// mimeDecoder decodes base64 as a stream, by the rules of
// java.util.Base64.getMimeDecoder(), which the Java service uses for a
// publish attachment:
//   - a byte outside the base64 alphabet is skipped (line breaks, and
//     anything else);
//   - padding is not required; a "=" ends the data;
//   - a single left-over character is an error; so is "=" at the start of a
//     group, or one "=" after two characters that is not followed at once by
//     a second "=";
//   - after the padding only bytes outside the alphabet may follow.
//
// It also notes whether the text had any character that is not white space
// (the Java service answers a blank text differently).
type mimeDecoder struct {
	src io.Reader
	buf [32 << 10]byte

	bits    uint32
	have    int  // characters in the open group: 0..3
	padded  bool // the "=" that ends the data was read
	needPad bool // the next byte must be the second "="
	out     []byte
	err     error
	// nonBlank: a character other than white space was seen.
	nonBlank bool
	// bad: the text was not base64 (err is errNotBase64 then).
	bad bool
}

func newMimeDecoder(src io.Reader) *mimeDecoder { return &mimeDecoder{src: src} }

var base64Value = func() (t [256]int8) {
	for i := range t {
		t[i] = -1
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for i := 0; i < len(alphabet); i++ {
		t[alphabet[i]] = int8(i)
	}
	return t
}()

func (d *mimeDecoder) fail() {
	d.bad, d.err = true, errNotBase64
}

func (d *mimeDecoder) feed(chunk []byte) {
	for _, c := range chunk {
		if d.err != nil {
			return
		}
		if c > ' ' {
			d.nonBlank = true
		}
		if d.needPad {
			if c != '=' {
				d.fail()
				return
			}
			d.needPad = false
			continue
		}
		v := base64Value[c]
		if d.padded {
			if v >= 0 {
				d.fail() // data after the padding
			}
			continue
		}
		if c == '=' {
			switch d.have {
			case 0:
				d.fail()
				return
			case 2:
				d.needPad = true
			}
			d.padded = true
			continue
		}
		if v < 0 {
			continue
		}
		d.bits = d.bits<<6 | uint32(v)
		d.have++
		if d.have == 4 {
			d.out = append(d.out, byte(d.bits>>16), byte(d.bits>>8), byte(d.bits))
			d.bits, d.have = 0, 0
		}
	}
}

// finish handles the end of the text.
func (d *mimeDecoder) finish() {
	if d.err != nil {
		return
	}
	switch {
	case d.needPad, d.have == 1:
		d.fail()
		return
	case d.have == 2:
		d.out = append(d.out, byte(d.bits>>4))
	case d.have == 3:
		d.out = append(d.out, byte(d.bits>>10), byte(d.bits>>2))
	}
	d.have = 0
	d.err = io.EOF
}

func (d *mimeDecoder) Read(p []byte) (int, error) {
	for len(d.out) == 0 {
		if d.err != nil {
			return 0, d.err
		}
		n, err := d.src.Read(d.buf[:])
		d.feed(d.buf[:n])
		if err == io.EOF {
			d.finish()
		} else if err != nil && d.err == nil {
			d.err = err
		}
	}
	n := copy(p, d.out)
	d.out = d.out[n:]
	return n, nil
}
