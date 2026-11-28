package main

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Automatic column layout inference.
//
// A game table has no header: the row layout comes from a struct inside the game program. When that struct list
// has no entry for a table (or one that does not fit this build) the layout can still be found from the bytes,
// because the table ends with an MD5 of the sum of all its fields: a guessed layout is accepted only if it
// reproduces that footer, and the caller then also requires a byte-exact round trip through the csv.
//
// Two searches:
//   - fixed-size rows (the table size is rows x S): every tiling of the S bytes by byte/uint16/int16/uint32/
//     int32/single fields is searched, cheapest first (small values are cheap), merging tilings that give the
//     same sum. A string field of one character shows up as two uint16 here, which is the same bytes and sum.
//   - rows with text columns: the row boundaries of the first rows are found from the ID column (a uint32 that
//     counts up), the column kinds of those rows are searched, and each candidate is parsed over the whole table.
//
// A layout found this way is a best guess for the column TYPES (the table bytes are exact); it is marked
// "inferred" everywhere.

var debugInfer = false

var inferBeam = 30000

var inferFieldPenalty = 3.0

var inferRunBonus = 1.0

var inferTrace func(o int, cur map[int64]fixedCand)

var inferKinds = []byte{'b', 'H', 'h', 'I', 'i', 'f'}

var inferSize = map[byte]int{'b': 1, 'H': 2, 'h': 2, 'I': 4, 'i': 4, 'f': 4}

var inferType = map[byte]string{'b': "byte", 'H': "uint16", 'h': "int16", 'I': "uint32", 'i': "int32", 'f': "single", 's': "string"}

func kindsToFields(k string) []resField {
	fs := make([]resField, len(k))
	for i := 0; i < len(k); i++ {
		fs[i] = resField{Name: fmt.Sprintf("Unkown%d", i+1), Type: inferType[k[i]]}
	}
	return fs
}

// splitResTable returns the row count, the row bytes and the footer text of a table, or ok=false when the
// bytes are not a table with a 32-character footer.
func splitResTable(b []byte) (n int, body []byte, foot string, ok bool) {
	if len(b) < 4+2+32+1 {
		return
	}
	le := binary.LittleEndian
	n = int(le.Uint32(b))
	if le.Uint16(b[len(b)-34:]) != 32 {
		return
	}
	foot = string(b[len(b)-32:])
	if _, err := hex.DecodeString(foot); err != nil {
		return
	}
	body = b[4 : len(b)-34]
	return n, body, foot, n > 0 && len(body) > 0
}

func sumFits(sum int64, foot string) bool {
	h := md5.Sum([]byte(strconv.FormatInt(sum, 10)))
	return hex.EncodeToString(h[:]) == foot
}

// inferLayouts returns layouts (best first, at most 4) that reproduce the table's footer, or nil.
func inferLayouts(b []byte, budget time.Duration) [][]resField {
	n, body, foot, ok := splitResTable(b)
	if !ok {
		return nil
	}
	deadline := time.Now().Add(budget)
	var out [][]resField
	if len(body)%n == 0 {
		for _, k := range inferFixed(body, n, len(body)/n, foot, deadline) {
			out = append(out, kindsToFields(k))
		}
	}
	if len(out) == 0 {
		for _, k := range inferVar(body, n, foot, deadline) {
			out = append(out, kindsToFields(k))
		}
	}
	return out
}

// ---- fixed-size rows ----

type fixedCand struct {
	cost  float64
	kinds string
}

// plausibleFloat: real game values are zero or of a sensible size; two characters of text read as a float give a tiny denormal.
func plausibleFloat(f float32) bool {
	if f != f || math.IsInf(float64(f), 0) {
		return false
	}
	a := math.Abs(float64(f))
	return a == 0 || (a >= 1e-9 && a <= 1e10)
}

// smallTopByte: in at least 90% of the sampled rows the byte at column o is 0..0x0f or 0xf0..0xff (the top byte of a
// small or small negative number).
func smallTopByte(body []byte, n, S, o int) bool {
	step := 1
	if n > 400 {
		step = n / 400
	}
	good, all := 0, 0
	for r := 0; r < n; r += step {
		c := body[r*S+o]
		all++
		if c <= 0x0f || c >= 0xf0 {
			good++
		}
	}
	return good*10 >= all*9
}

func bitsOf(v float64) float64 { return math.Log2(1 + math.Abs(v)) }

func inferFixed(body []byte, n, S int, foot string, deadline time.Time) []string {
	// first assume fields sit at their natural alignment (as in most tables), then without that assumption
	// and first that a wider number has a small top byte (as numbers in game tables do), which keeps text and
	// small neighbouring byte fields from being merged into one wide number
	for _, pass := range [][2]bool{{true, true}, {false, true}, {false, false}} {
		if out := inferFixedPass(body, n, S, foot, deadline, pass[0], pass[1]); len(out) > 0 {
			return out
		}
	}
	return nil
}

func inferFixedPass(body []byte, n, S int, foot string, deadline time.Time, aligned, strict bool) []string {
	le := binary.LittleEndian
	type col struct {
		sum  int64
		cost float64
		ok   bool
	}
	cols := make([][6]col, S) // [offset][kind index]
	// sample rows for the cost, all rows for the sums
	step := 1
	if n > 200 {
		step = n / 200
	}
	for o := 0; o < S; o++ {
		for ki, k := range inferKinds {
			w := inferSize[k]
			if o+w > S {
				continue
			}
			var sum int64
			var cost float64
			samples := 0
			allInt := true
			valid := true
			for r := 0; r < n && valid; r++ {
				p := r*S + o
				var v float64
				switch k {
				case 'b':
					v = float64(body[p])
					sum += int64(body[p])
				case 'H':
					x := le.Uint16(body[p:])
					v = float64(x)
					sum += int64(x)
				case 'h':
					x := int16(le.Uint16(body[p:]))
					v = float64(x)
					sum += int64(x)
				case 'I':
					x := le.Uint32(body[p:])
					v = float64(x)
					sum += int64(x)
				case 'i':
					x := int32(le.Uint32(body[p:]))
					v = float64(x)
					sum += int64(x)
				case 'f':
					f := math.Float32frombits(le.Uint32(body[p:]))
					if !plausibleFloat(f) {
						valid = false
						break
					}
					v = float64(f)
					sum += floorSingle(f)
				}
				if r%step == 0 {
					samples++
					if k == 'f' {
						if v == math.Trunc(v) {
							cost += bitsOf(v) + 2
						} else {
							s := strconv.FormatFloat(v, 'g', -1, 32)
							cost += float64(len(strings.NewReplacer(".", "", "-", "", "e+0", "", "e-0", "").Replace(s)))*2 + 4
							allInt = false
						}
					} else {
						cost += bitsOf(v)
					}
				}
			}
			if !valid || samples == 0 {
				continue
			}
			if strict && (k == 'H' || k == 'h' || k == 'I' || k == 'i') && !smallTopByte(body, n, S, o+w-1) {
				continue
			}
			c := cost / float64(samples)
			if k == 'f' && allInt {
				c += 1.5
			}
			if k == 'h' || k == 'i' {
				c += 0.3
			}
			cols[o][ki] = col{sum: sum, cost: c + inferFieldPenalty, ok: true}
		}
	}
	beam := inferBeam
	dp := make([]map[int64]fixedCand, S+1)
	dp[0] = map[int64]fixedCand{0: {}}
	for o := 0; o < S; o++ {
		if time.Now().After(deadline) {
			return nil
		}
		cur := dp[o]
		if inferTrace != nil {
			inferTrace(o, cur)
		}
		if len(cur) > beam {
			type kv struct {
				s int64
				c fixedCand
			}
			all := make([]kv, 0, len(cur))
			for s, c := range cur {
				all = append(all, kv{s, c})
			}
			sort.Slice(all, func(i, j int) bool { return all[i].c.cost < all[j].c.cost })
			cur = make(map[int64]fixedCand, beam)
			for _, e := range all[:beam] {
				cur[e.s] = e.c
			}
		}
		for s, c := range cur {
			for ki, k := range inferKinds {
				cl := cols[o][ki]
				if !cl.ok {
					continue
				}
				e := o + inferSize[k]
				cost := c.cost + cl.cost
				if aligned && o%inferSize[k] != 0 {
					cost += 6
				}
				if l := len(c.kinds); l > 0 && c.kinds[l-1] == k {
					cost -= inferRunBonus // tables repeat the same kind in runs
				}
				if dp[e] == nil {
					dp[e] = map[int64]fixedCand{}
				}
				ns := s + cl.sum
				if old, has := dp[e][ns]; !has || old.cost > cost {
					dp[e][ns] = fixedCand{cost, c.kinds + string(k)}
				}
			}
		}
		if o > 0 {
			dp[o] = nil
		}
	}
	var hits []fixedCand
	for s, c := range dp[S] {
		if sumFits(s, foot) {
			hits = append(hits, c)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].cost < hits[j].cost })
	var out []string
	for i := 0; i < len(hits) && i < 4; i++ {
		out = append(out, hits[i].kinds)
	}
	return out
}

// ---- rows with text columns ----

// plausibleString returns the end of a string field starting at p (not past limit), or -1.
func plausibleString(b []byte, p, limit int) int {
	if p+2 > limit {
		return -1
	}
	l := int(binary.LittleEndian.Uint16(b[p:]))
	e := p + 2 + 2*l
	if e > limit {
		return -1
	}
	for i := 0; i < l; i++ {
		c := binary.LittleEndian.Uint16(b[p+2+2*i:])
		if c < 0x20 && c != 9 && c != 10 && c != 13 {
			return -1
		}
	}
	return e
}

// idStarts finds the starts of the first rows by following the ID column (uint32 counting up by at most 3).
func idStarts(body []byte, m int, K uint32) []int {
	if len(body) < 8 {
		return nil
	}
	le := binary.LittleEndian
	starts := []int{0}
	v := le.Uint32(body)
	for r := 0; r < m; r++ {
		s := starts[len(starts)-1]
		found := -1
		for q := s + 6; q+4 <= len(body); q++ {
			x := le.Uint32(body[q:])
			if x > v && x-v <= K {
				found = q
				v = x
				break
			}
		}
		if found < 0 {
			break
		}
		starts = append(starts, found)
	}
	return starts
}

type ptrState struct {
	ptr   []int
	cost  float64
	kinds string
}

func inferVar(body []byte, n int, foot string, deadline time.Time) []string {
	// the first rows are cut out by following the ID column; an ID jump (8 -> 100) breaks that, so a few
	// settings (ID step, number of rows) are tried
	for _, K := range []uint32{3, 200, 1 << 20} {
		for _, m := range []int{8, 5, 3} {
			if time.Now().After(deadline) {
				return nil
			}
			starts := idStarts(body, m, K)
			if len(starts) < 3 {
				continue
			}
			if out := inferVarRows(body, n, foot, starts, deadline); len(out) > 0 {
				return out
			}
		}
	}
	return nil
}

func inferVarRows(body []byte, n int, foot string, starts []int, deadline time.Time) []string {
	le := binary.LittleEndian
	ends := starts[1:]
	st := starts[:len(starts)-1]
	rows := len(st)
	key := func(p []int) string { return fmt.Sprint(p) }
	cur := map[string]*ptrState{key(st): {ptr: st}}
	var cands []fixedCand
	kinds := []byte{'b', 'H', 'I', 'f', 's'}
	for depth := 0; depth < 40 && len(cur) > 0 && time.Now().Before(deadline); depth++ {
		next := map[string]*ptrState{}
		for _, s := range cur {
			done := true
			for i := range s.ptr {
				if s.ptr[i] != ends[i] {
					done = false
					break
				}
			}
			if done && s.kinds != "" {
				cands = append(cands, fixedCand{s.cost, s.kinds})
			}
			for _, k := range kinds {
				np := make([]int, rows)
				ok := true
				var cost float64
				for i := 0; i < rows && ok; i++ {
					p := s.ptr[i]
					if k == 's' {
						e := plausibleString(body, p, ends[i])
						if e < 0 {
							ok = false
							break
						}
						np[i] = e
						continue
					}
					w := inferSize[k]
					if p+w > ends[i] {
						ok = false
						break
					}
					var v float64
					switch k {
					case 'b':
						v = float64(body[p])
					case 'H':
						v = float64(le.Uint16(body[p:]))
					case 'I':
						v = float64(le.Uint32(body[p:]))
					case 'f':
						f := math.Float32frombits(le.Uint32(body[p:]))
						if !plausibleFloat(f) {
							ok = false
							break
						}
						v = bitsOf(float64(f)) + 3
						cost += v
						np[i] = p + w
						continue
					}
					cost += bitsOf(v)
					np[i] = p + w
				}
				if !ok {
					continue
				}
				c := s.cost + 5 + cost/float64(rows)
				if k == 's' {
					c = s.cost + 8
				}
				kk := key(np)
				if old, has := next[kk]; !has || old.cost > c {
					next[kk] = &ptrState{ptr: np, cost: c, kinds: s.kinds + string(k)}
				}
			}
		}
		if len(next) > 4000 {
			all := make([]*ptrState, 0, len(next))
			for _, s := range next {
				all = append(all, s)
			}
			sort.Slice(all, func(i, j int) bool { return all[i].cost < all[j].cost })
			next = map[string]*ptrState{}
			for _, s := range all[:4000] {
				next[key(s.ptr)] = s
			}
		}
		cur = next
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].cost < cands[j].cost })
	if len(cands) > 60 {
		cands = cands[:60]
	}
	if debugInfer {
		for _, c := range cands {
			println("cand", c.kinds, int(c.cost))
		}
	}
	var out []string
	for _, c := range cands {
		if k := verifyVar(body, n, c.kinds, foot); k != "" {
			out = append(out, k)
			if len(out) >= 3 {
				break
			}
		}
	}
	return out
}

// verifyVar parses the whole table with the candidate column kinds and tries signed readings of the
// uint16/uint32 columns that need them; it returns the kinds that reproduce the footer, or "".
func verifyVar(body []byte, n int, kinds, foot string) string {
	le := binary.LittleEndian
	nc := len(kinds)
	us := make([]int64, nc) // unsigned sums
	ss := make([]int64, nc) // signed sums (same as unsigned for kinds without a signed reading)
	p := 0
	for r := 0; r < n; r++ {
		for c := 0; c < nc; c++ {
			switch kinds[c] {
			case 's':
				e := plausibleString(body, p, len(body))
				if e < 0 {
					return ""
				}
				l := int64(le.Uint16(body[p:]))
				x := l
				for q := p + 2; q < e; q += 2 {
					ch := le.Uint16(body[q:])
					x += int64(ch&0xFF) + int64(ch>>8)
				}
				us[c] += x
				ss[c] += x
				p = e
			case 'b':
				if p+1 > len(body) {
					return ""
				}
				us[c] += int64(body[p])
				ss[c] += int64(body[p])
				p++
			case 'H':
				if p+2 > len(body) {
					return ""
				}
				x := le.Uint16(body[p:])
				us[c] += int64(x)
				ss[c] += int64(int16(x))
				p += 2
			case 'I':
				if p+4 > len(body) {
					return ""
				}
				x := le.Uint32(body[p:])
				us[c] += int64(x)
				ss[c] += int64(int32(x))
				p += 4
			case 'f':
				if p+4 > len(body) {
					return ""
				}
				f := math.Float32frombits(le.Uint32(body[p:]))
				if !plausibleFloat(f) {
					return ""
				}
				v := floorSingle(f)
				us[c] += v
				ss[c] += v
				p += 4
			}
		}
	}
	if p != len(body) {
		return ""
	}
	var base int64
	var flex []int
	for c := 0; c < nc; c++ {
		if us[c] != ss[c] {
			flex = append(flex, c)
		}
		base += us[c]
	}
	if len(flex) > 16 {
		return ""
	}
	for mask := 0; mask < 1<<len(flex); mask++ {
		sum := base
		for i, c := range flex {
			if mask>>i&1 == 1 {
				sum += ss[c] - us[c]
			}
		}
		if sumFits(sum, foot) {
			out := []byte(kinds)
			for i, c := range flex {
				if mask>>i&1 == 1 {
					if out[c] == 'H' {
						out[c] = 'h'
					} else {
						out[c] = 'i'
					}
				}
			}
			return string(out)
		}
	}
	return ""
}
