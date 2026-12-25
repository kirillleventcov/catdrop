// Package qr draws a QR code: the way an invitation gets from one screen to
// a phone without going through anyone's chat app.
//
// It writes the one kind catdrop needs, text as bytes (ISO/IEC 18004 byte
// mode) in a code of any size up to version 40, and it does so without a
// dependency because of what the text is. An invitation is a secret, and the
// fewer programs handed one the better.
package qr

import (
	"errors"
	"strings"
)

// Level is how much of a code can be damaged or covered and still be read.
type Level int

const (
	Low    Level = iota // about 7%
	Medium              // about 15%
)

// ErrTooLong is returned for text no code can hold.
var ErrTooLong = errors.New("too long for a QR code")

// Quiet is how many modules of empty margin a reader needs on every side.
const Quiet = 4

// Code is a QR code: a square of dark and light modules.
type Code struct {
	// Size is the number of modules along each side, without the margin.
	Size    int
	version int
	level   Level
	dark    []bool
	fixed   []bool // modules that are part of the pattern, not the text
}

// Dark reports whether the module in column x of row y is dark. Outside the
// code, which is the margin, everything is light.
func (c *Code) Dark(x, y int) bool {
	return x >= 0 && y >= 0 && x < c.Size && y < c.Size && c.dark[y*c.Size+x]
}

// Encode returns the smallest code that holds text at the given level.
func Encode(text string, level Level) (*Code, error) {
	data := []byte(text)
	version := 0
	for v := 1; v <= 40; v++ {
		if headerBits(v)+8*len(data) <= 8*dataWords(v, level) {
			version = v
			break
		}
	}
	if version == 0 {
		return nil, ErrTooLong
	}

	size := 17 + 4*version
	c := &Code{Size: size, version: version, level: level,
		dark: make([]bool, size*size), fixed: make([]bool, size*size)}
	c.drawPatterns()
	c.drawWords(interleave(pack(data, version, level), version, level))
	c.chooseMask()
	return c, nil
}

// headerBits is the length of what goes before the text: four bits that say
// "bytes follow" and the count of them.
func headerBits(version int) int {
	if version < 10 {
		return 4 + 8
	}
	return 4 + 16
}

// pack writes the text and its header into data words and fills up the rest.
func pack(data []byte, version int, level Level) []byte {
	var b bitWriter
	b.write(0b0100, 4)
	b.write(uint(len(data)), headerBits(version)-4)
	for _, d := range data {
		b.write(uint(d), 8)
	}
	capacity := dataWords(version, level)
	b.write(0, min(4, 8*capacity-b.n))
	b.write(0, (8-b.n%8)%8)
	for pad := byte(0xEC); len(b.b) < capacity; pad ^= 0xEC ^ 0x11 {
		b.write(uint(pad), 8)
	}
	return b.b
}

type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) write(v uint, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[w.n/8] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

// The standard's tables: for each version, how many error correction words
// each block carries and how many blocks there are.
var (
	eccPerBlock = [2][41]int{
		Low: {0, 7, 10, 15, 20, 26, 18, 20, 24, 30, 18, 20, 24, 26, 30, 22, 24, 28, 30, 28, 28,
			28, 28, 30, 30, 26, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
		Medium: {0, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26,
			26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28},
	}
	blocks = [2][41]int{
		Low: {0, 1, 1, 1, 1, 1, 2, 2, 2, 2, 4, 4, 4, 4, 4, 6, 6, 6, 6, 7, 8,
			8, 9, 9, 10, 12, 12, 12, 13, 14, 15, 16, 17, 18, 19, 19, 20, 21, 22, 24, 25},
		Medium: {0, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16,
			17, 17, 18, 20, 21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49},
	}
)

// rawModules is how many modules a version has left for words once every
// pattern is drawn.
func rawModules(version int) int {
	n := (16*version+128)*version + 64
	if version >= 2 {
		align := version/7 + 2
		n -= (25*align-10)*align - 55
		if version >= 7 {
			n -= 36
		}
	}
	return n
}

func dataWords(version int, level Level) int {
	return rawModules(version)/8 - eccPerBlock[level][version]*blocks[level][version]
}

// interleave splits the data into blocks, gives each its error correction
// words, and deals the blocks out word by word, so that a smudge in one place
// costs every block a little rather than one block everything.
func interleave(data []byte, version int, level Level) []byte {
	n, ecc := blocks[level][version], eccPerBlock[level][version]
	raw := rawModules(version) / 8
	short := raw/n - ecc // data words in the shorter blocks
	long := raw % n      // how many blocks carry one word more
	gen := generator(ecc)

	var datas, eccs [][]byte
	for i := range n {
		size := short
		if i >= n-long {
			size++
		}
		datas = append(datas, data[:size])
		eccs = append(eccs, remainder(data[:size], gen))
		data = data[size:]
	}
	out := make([]byte, 0, raw)
	for i := range short + 1 {
		for _, d := range datas {
			if i < len(d) {
				out = append(out, d[i])
			}
		}
	}
	for i := range ecc {
		for _, e := range eccs {
			out = append(out, e[i])
		}
	}
	return out
}

// multiply is multiplication in the field the error correction works in,
// GF(2^8) modulo x^8 + x^4 + x^3 + x^2 + 1.
func multiply(a, b byte) byte {
	var z int
	for i := 7; i >= 0; i-- {
		z = z<<1 ^ (z>>7)*0x11D
		z ^= int(b>>i&1) * int(a)
	}
	return byte(z)
}

// generator returns the coefficients, below the leading 1, of the polynomial
// whose roots are the first n powers of 2.
func generator(n int) []byte {
	g := make([]byte, n)
	g[n-1] = 1
	root := byte(1)
	for range n {
		for j := range g {
			g[j] = multiply(g[j], root)
			if j+1 < n {
				g[j] ^= g[j+1]
			}
		}
		root = multiply(root, 2)
	}
	return g
}

// remainder divides data by the generator: the error correction words.
func remainder(data, gen []byte) []byte {
	r := make([]byte, len(gen))
	for _, d := range data {
		f := d ^ r[0]
		copy(r, r[1:])
		r[len(r)-1] = 0
		for i, g := range gen {
			r[i] ^= multiply(g, f)
		}
	}
	return r
}

func (c *Code) set(x, y int, dark bool) {
	c.dark[y*c.Size+x] = dark
	c.fixed[y*c.Size+x] = true
}

// drawPatterns draws everything that is the same whatever the text says.
func (c *Code) drawPatterns() {
	for i := range c.Size {
		c.set(6, i, i%2 == 0)
		c.set(i, 6, i%2 == 0)
	}
	c.drawFinder(3, 3)
	c.drawFinder(c.Size-4, 3)
	c.drawFinder(3, c.Size-4)

	at := c.alignment()
	last := len(at) - 1
	for i, x := range at {
		for j, y := range at {
			// Not where a finder already is.
			if i == 0 && j == 0 || i == 0 && j == last || i == last && j == 0 {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					c.set(x+dx, y+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	c.drawFormat(0) // reserves the space; the real one follows the mask
	c.drawVersion()
}

// drawFinder draws one of the three corner squares, and the light border that
// sets it off from the rest.
func (c *Code) drawFinder(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			x, y := cx+dx, cy+dy
			if x < 0 || y < 0 || x >= c.Size || y >= c.Size {
				continue
			}
			d := max(abs(dx), abs(dy))
			c.set(x, y, d != 2 && d != 4)
		}
	}
}

// alignment returns the rows, and columns, the small squares are centred on.
func (c *Code) alignment() []int {
	if c.version == 1 {
		return nil
	}
	n := c.version/7 + 2
	step := (c.version*8 + n*3 + 5) / (n*4 - 4) * 2
	at := make([]int, n)
	at[0] = 6
	for i, pos := n-1, c.Size-7; i > 0; i, pos = i-1, pos-step {
		at[i] = pos
	}
	return at
}

// drawFormat writes the level and the mask, twice, with their own error
// correction: a reader needs them before it can make sense of anything else.
func (c *Code) drawFormat(mask int) {
	level := map[Level]int{Low: 1, Medium: 0}[c.level]
	data := level<<3 | mask
	rem := data
	for range 10 {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	bits := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return bits>>i&1 != 0 }

	for i := range 6 {
		c.set(8, i, bit(i))
	}
	c.set(8, 7, bit(6))
	c.set(8, 8, bit(7))
	c.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		c.set(14-i, 8, bit(i))
	}
	for i := range 8 {
		c.set(c.Size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		c.set(8, c.Size-15+i, bit(i))
	}
	c.set(8, c.Size-8, true)
}

// drawVersion writes the version, twice, on codes large enough that a reader
// could miscount the modules.
func (c *Code) drawVersion() {
	if c.version < 7 {
		return
	}
	rem := c.version
	for range 12 {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	bits := c.version<<12 | rem
	for i := range 18 {
		dark := bits>>i&1 != 0
		a, b := c.Size-11+i%3, i/3
		c.set(a, b, dark)
		c.set(b, a, dark)
	}
}

// drawWords fills the space left with the words, in the standard's zigzag:
// two columns at a time from the right, up and then down.
func (c *Code) drawWords(words []byte) {
	i := 0
	for right := c.Size - 1; right >= 1; right -= 2 {
		if right == 6 { // the timing column is skipped whole
			right = 5
		}
		for vert := range c.Size {
			for j := range 2 {
				x, y := right-j, vert
				if (right+1)&2 == 0 {
					y = c.Size - 1 - vert
				}
				if !c.fixed[y*c.Size+x] && i < 8*len(words) {
					c.dark[y*c.Size+x] = words[i/8]>>(7-i%8)&1 != 0
					i++
				}
			}
		}
	}
}

// chooseMask flips the text's modules by whichever of the eight patterns
// leaves the code easiest to read, by the standard's own scoring.
func (c *Code) chooseMask() {
	best, least := 0, -1
	for m := range 8 {
		c.applyMask(m)
		c.drawFormat(m)
		if p := c.penalty(); least < 0 || p < least {
			best, least = m, p
		}
		c.applyMask(m) // applying it again takes it off
	}
	c.applyMask(best)
	c.drawFormat(best)
}

func (c *Code) applyMask(mask int) {
	for y := range c.Size {
		for x := range c.Size {
			var flip bool
			switch mask {
			case 0:
				flip = (x+y)%2 == 0
			case 1:
				flip = y%2 == 0
			case 2:
				flip = x%3 == 0
			case 3:
				flip = (x+y)%3 == 0
			case 4:
				flip = (x/3+y/2)%2 == 0
			case 5:
				flip = x*y%2+x*y%3 == 0
			case 6:
				flip = (x*y%2+x*y%3)%2 == 0
			case 7:
				flip = ((x+y)%2+x*y%3)%2 == 0
			}
			if i := y*c.Size + x; flip && !c.fixed[i] {
				c.dark[i] = !c.dark[i]
			}
		}
	}
}

// penalty scores how hard the code would be to read: long runs of one
// colour, solid squares, anything that looks like a finder, and too much of
// either colour.
func (c *Code) penalty() int {
	score, darkCount := 0, 0
	line := make([]bool, c.Size)
	for i := range c.Size {
		for j := range c.Size {
			line[j] = c.dark[i*c.Size+j]
			if line[j] {
				darkCount++
			}
		}
		score += linePenalty(line)
		for j := range c.Size {
			line[j] = c.dark[j*c.Size+i]
		}
		score += linePenalty(line)
	}
	for y := range c.Size - 1 {
		for x := range c.Size - 1 {
			d := c.dark[y*c.Size+x]
			if d == c.dark[y*c.Size+x+1] && d == c.dark[(y+1)*c.Size+x] && d == c.dark[(y+1)*c.Size+x+1] {
				score += 3
			}
		}
	}
	// Ten points for every 5% the balance is away from even.
	total := c.Size * c.Size
	score += abs(darkCount*20-total*10) / total * 10
	return score
}

// finderLike is a finder's profile with its light border on one side.
var finderLike = [2][11]bool{
	{true, false, true, true, true, false, true, false, false, false, false},
	{false, false, false, false, true, false, true, true, true, false, true},
}

func linePenalty(line []bool) int {
	score, run := 0, 0
	for i := range line {
		if i > 0 && line[i] == line[i-1] {
			run++
		} else {
			run = 1
		}
		switch {
		case run == 5:
			score += 3
		case run > 5:
			score++
		}
	}
	for i := 0; i+11 <= len(line); i++ {
		for _, f := range finderLike {
			if [11]bool(line[i:i+11]) == f {
				score += 40
			}
		}
	}
	return score
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Width is how many columns Terminal's drawing takes up.
func (c *Code) Width() int { return c.Size + 2*Quiet }

// Terminal draws the code with half blocks, two rows of modules to a line of
// text, margin included. The colours are set outright, black on white: left
// to the terminal's own, a dark theme would show the code inverted, which
// many phones will not read. They are the two from the 256-colour cube, which
// themes leave alone and terminals without true colour still have.
func (c *Code) Terminal() string {
	const on, off = "\x1b[38;5;16;48;5;231m", "\x1b[0m"
	var b strings.Builder
	for y := -Quiet; y < c.Size+Quiet; y += 2 {
		b.WriteString(on)
		for x := -Quiet; x < c.Size+Quiet; x++ {
			switch top, bottom := c.Dark(x, y), c.Dark(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString(off + "\n")
	}
	return b.String()
}

// Rows returns the modules as one string per row, '1' for dark, without the
// margin: a form a web page can be sent.
func (c *Code) Rows() []string {
	rows := make([]string, c.Size)
	for y := range rows {
		var b strings.Builder
		for x := range c.Size {
			if c.Dark(x, y) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		rows[y] = b.String()
	}
	return rows
}
