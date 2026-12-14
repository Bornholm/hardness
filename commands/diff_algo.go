package commands

import (
	"context"
	"errors"
	"math"
)

// This file finds the lines that differ between two sequences of interned
// lines, with the O(ND) algorithm of Eugene Myers ("An O(ND) Difference
// Algorithm and Its Variations", 1986) in its linear space form: a search
// from both ends meets in a middle snake, which splits the problem in two.
//
// GNU diff runs the same algorithm, with steps around it that change which
// of the minimal diffs it prints. They are reproduced here from its
// documented and observed behavior, so that the output is the same:
//   - the common prefix and suffix are set aside first, except for a few
//     lines of horizon;
//   - lines that have no match in the other file are marked changed before
//     the search, and so are lines with many matches when they sit among
//     such lines;
//   - the search prefers a deletion to an insertion when both reach as far;
//   - a search that costs too much settles for a good diagonal instead of
//     the best one, so that the time stays bounded;
//   - each run of changes is then slid as far down as it goes, and back up
//     to line up with a run of changes in the other file.

// errDiffCanceled is returned when the context ends during the search.
var errDiffCanceled = errors.New("diff canceled")

// diffResult holds the changed flags of the lines of both files.
type diffResult struct {
	changed [2][]bool
}

// diffLines marks the lines of a and b that are not part of the common
// subsequence. a and b hold the class of each line, from 0 to nclasses-1:
// equal lines have the same class. horizon is the number of lines of the common prefix and
// suffix that stay in the analysis, as GNU keeps its context lines.
//
// same tells whether line i of the first file and line j of the second are
// byte for byte the same: the common prefix and suffix are found that way,
// as GNU compares the bytes of the files before it splits them in lines.
func diffLines(ctx context.Context, a, b []int32, nclasses, horizon int, minimal bool, same func(i, j int) bool) (*diffResult, error) {
	res := &diffResult{changed: [2][]bool{make([]bool, len(a)), make([]bool, len(b))}}

	// The common prefix and suffix are set aside, minus the horizon.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && same(prefix, prefix) {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && same(len(a)-1-suffix, len(b)-1-suffix) {
		suffix++
	}
	prefix = max(prefix-horizon, 0)
	suffix = max(suffix-horizon, 0)
	equivs := [2][]int32{a[prefix : len(a)-suffix], b[prefix : len(b)-suffix]}
	changed := [2][]bool{
		res.changed[0][prefix : len(a)-suffix],
		res.changed[1][prefix : len(b)-suffix],
	}

	undiscarded, realIndex := discardConfusingLines(equivs, changed, nclasses, minimal)
	if err := ctx.Err(); err != nil {
		return nil, errDiffCanceled
	}

	m := &myers{
		ctx: ctx,
		xv:  undiscarded[0], yv: undiscarded[1],
		xchanged: changed[0], ychanged: changed[1],
		xreal: realIndex[0], yreal: realIndex[1],
	}
	diags := len(m.xv) + len(m.yv) + 3
	m.fd = make([]int32, diags)
	m.bd = make([]int32, diags)
	m.offset = len(m.yv) + 1
	// Past this cost, the search of one split settles for a good diagonal.
	// It grows as the square root of the size, and is at least 4096.
	m.tooExpensive = 1
	for d := diags; d != 0; d >>= 2 {
		m.tooExpensive <<= 1
	}
	m.tooExpensive = max(m.tooExpensive, 4096)
	if err := m.compare(len(m.xv), len(m.yv), minimal); err != nil {
		return nil, err
	}

	shiftBoundaries(equivs, changed)
	return res, nil
}

// discardConfusingLines marks changed the lines that cannot match, and
// returns the others, with their index in the analyzed part.
//
// A line with no match in the other file is changed in any diff. A line with
// many matches is set aside too when it sits in a run of lines without
// match, since it would only send the search down long useless paths.
func discardConfusingLines(equivs [2][]int32, changed [2][]bool, nclasses int, minimal bool) (undiscarded, realIndex [2][]int32) {
	var counts [2][]int32
	for f := range equivs {
		counts[f] = make([]int32, nclasses)
		for _, v := range equivs[f] {
			counts[f][v]++
		}
	}
	// 0: kept, 1: discarded, 2: discarded if among discarded lines.
	var discards [2][]byte
	for f := range equivs {
		n := len(equivs[f])
		discards[f] = make([]byte, n)
		other := counts[1-f]
		// Many is about five times the square root of n/64.
		many := 5
		for t := n / 64; ; {
			if t >>= 2; t <= 0 {
				break
			}
			many *= 2
		}
		for i, v := range equivs[f] {
			switch matches := int(other[v]); {
			case matches == 0:
				discards[f][i] = 1
			case matches > many:
				discards[f][i] = 2
			}
		}
	}
	for f := range equivs {
		resolveProvisional(discards[f])
	}
	for f := range equivs {
		for i, v := range equivs[f] {
			if minimal || discards[f][i] == 0 {
				undiscarded[f] = append(undiscarded[f], v)
				realIndex[f] = append(realIndex[f], int32(i))
			} else {
				changed[f][i] = true
			}
		}
	}
	return undiscarded, realIndex
}

// resolveProvisional keeps the provisional discards (2) only inside runs of
// discards that start and end with a line without match, where they are
// few, and away from the ends of the run.
func resolveProvisional(discards []byte) {
	n := len(discards)
	for i := 0; i < n; i++ {
		if discards[i] == 2 {
			discards[i] = 0
			continue
		}
		if discards[i] == 0 {
			continue
		}
		// The run of discards starting at i, and its provisional lines.
		j, provisional := i, 0
		for ; j < n && discards[j] != 0; j++ {
			if discards[j] == 2 {
				provisional++
			}
		}
		// The run ends with a line without match.
		for j > i && discards[j-1] == 2 {
			j--
			discards[j] = 0
			provisional--
		}
		length := j - i
		if provisional*4 > length {
			// Too many provisional lines: keep them all.
			for k := i; k < j; k++ {
				if discards[k] == 2 {
					discards[k] = 0
				}
			}
		} else {
			// A stretch of provisional lines longer than about the square
			// root of length/4 is kept.
			minimum := 1
			for t := length >> 2; ; {
				if t >>= 2; t <= 0 {
					break
				}
				minimum <<= 1
			}
			minimum++
			consec := 0
			for k := 0; k < length; k++ {
				switch {
				case discards[i+k] != 2:
					consec = 0
				case consec+1 == minimum:
					// Go back to the start of the stretch to keep it all.
					consec++
					k -= consec
				default:
					consec++
					if consec > minimum {
						discards[i+k] = 0
					}
				}
			}
			// Near each end of the run, until three lines without match
			// in a row or one at least eight lines in, the provisional
			// lines are kept.
			trimEnd := func(at func(k int) int) {
				consec := 0
				for k := 0; k < length; k++ {
					p := at(k)
					if k >= 8 && discards[p] == 1 {
						break
					}
					switch discards[p] {
					case 2:
						consec = 0
						discards[p] = 0
					case 0:
						consec = 0
					default:
						consec++
					}
					if consec == 3 {
						break
					}
				}
			}
			trimEnd(func(k int) int { return i + k })
			last := i + length - 1
			trimEnd(func(k int) int { return last - k })
		}
		// The scan goes on after the run.
		i = j - 1
	}
}

// myers holds the state of the search over the lines that were not
// discarded.
type myers struct {
	ctx                context.Context
	xv, yv             []int32
	xchanged, ychanged []bool
	xreal, yreal       []int32
	// fd and bd hold, by diagonal x-y plus offset, the furthest x reached
	// forward and backward.
	fd, bd       []int32
	offset       int
	tooExpensive int
	ops          int
}

// span is a part of the problem still to solve.
type diffSpan struct {
	xoff, xlim, yoff, ylim int
	minimal                bool
}

// compare marks the changed lines of xv[:xlim] and yv[:ylim]. It works from a
// stack instead of recursing, so that the depth of the Go stack does not
// grow with the input: on WebAssembly each call is costly and the stack of
// the engine small.
func (m *myers) compare(xlim, ylim int, minimal bool) error {
	stack := []diffSpan{{0, xlim, 0, ylim, minimal}}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for s.xoff < s.xlim && s.yoff < s.ylim && m.xv[s.xoff] == m.yv[s.yoff] {
			s.xoff++
			s.yoff++
		}
		for s.xoff < s.xlim && s.yoff < s.ylim && m.xv[s.xlim-1] == m.yv[s.ylim-1] {
			s.xlim--
			s.ylim--
		}
		switch {
		case s.xoff == s.xlim:
			for y := s.yoff; y < s.ylim; y++ {
				m.ychanged[m.yreal[y]] = true
			}
		case s.yoff == s.ylim:
			for x := s.xoff; x < s.xlim; x++ {
				m.xchanged[m.xreal[x]] = true
			}
		default:
			xmid, ymid, loMinimal, hiMinimal, err := m.middle(s.xoff, s.xlim, s.yoff, s.ylim, s.minimal)
			if err != nil {
				return err
			}
			stack = append(stack,
				diffSpan{xmid, s.xlim, ymid, s.ylim, hiMinimal},
				diffSpan{s.xoff, xmid, s.yoff, ymid, loMinimal})
		}
	}
	return nil
}

// checkEvery is how many steps of the search run between two looks at the
// context.
const checkEvery = 1 << 14

// tick counts steps of the search, and reports when the context ended.
func (m *myers) tick(steps int) error {
	if m.ops += steps; m.ops >= checkEvery {
		m.ops = 0
		if m.ctx.Err() != nil {
			return errDiffCanceled
		}
	}
	return nil
}

// middle finds where to split xv[xoff:xlim] against yv[yoff:ylim]: the
// middle of a shortest edit script, or past tooExpensive a point on a good
// one. loMinimal and hiMinimal tell whether each half must still be solved
// exactly.
func (m *myers) middle(xoff, xlim, yoff, ylim int, findMinimal bool) (xmid, ymid int, loMinimal, hiMinimal bool, err error) {
	// The snakes compare within the span only; slicing it lets the
	// compiler drop most bounds checks.
	xs, ys := m.xv[:xlim], m.yv[:ylim]
	xb, yb := m.xv[xoff:xlim], m.yv[yoff:ylim]
	o := m.offset
	fd, bd := m.fd, m.bd
	dmin, dmax := xoff-ylim, xlim-yoff
	fmid, bmid := xoff-yoff, xlim-ylim
	fmin, fmax := fmid, fmid
	bmin, bmax := bmid, bmid
	odd := (fmid-bmid)&1 != 0
	fd[o+fmid] = int32(xoff)
	bd[o+bmid] = int32(xlim)

	for c := 1; ; c++ {
		// One more step forward. The diagonals out of range get a value
		// that loses every comparison.
		if fmin > dmin {
			fmin--
			fd[o+fmin-1] = -1
		} else {
			fmin++
		}
		if fmax < dmax {
			fmax++
			fd[o+fmax+1] = -1
		} else {
			fmax--
		}
		for d := fmax; d >= fmin; d -= 2 {
			tlo, thi := int(fd[o+d-1]), int(fd[o+d+1])
			// From diagonal d-1 a deletion, from d+1 an insertion: the
			// deletion wins a tie.
			x := thi
			if tlo >= thi {
				x = tlo + 1
			}
			y := x - d
			for uint(x) < uint(len(xs)) && uint(y) < uint(len(ys)) && xs[x] == ys[y] {
				x++
				y++
			}
			fd[o+d] = int32(x)
			if odd && bmin <= d && d <= bmax && int(bd[o+d]) <= x {
				return x, y, true, true, nil
			}
		}

		// One more step backward.
		if bmin > dmin {
			bmin--
			bd[o+bmin-1] = math.MaxInt32
		} else {
			bmin++
		}
		if bmax < dmax {
			bmax++
			bd[o+bmax+1] = math.MaxInt32
		} else {
			bmax--
		}
		for d := bmax; d >= bmin; d -= 2 {
			tlo, thi := int(bd[o+d-1]), int(bd[o+d+1])
			x := thi - 1
			if tlo < thi {
				x = tlo
			}
			y := x - d
			for i, j := x-xoff-1, y-yoff-1; uint(i) < uint(len(xb)) && uint(j) < uint(len(yb)) && xb[i] == yb[j]; i, j = i-1, j-1 {
				x--
				y--
			}
			bd[o+d] = int32(x)
			if !odd && fmin <= d && d <= fmax && x <= int(fd[o+d]) {
				return x, y, true, true, nil
			}
		}
		// A pass costs about one step per diagonal, plus the snakes, which
		// add up to at most the size of the span over the whole search.
		if err := m.tick(fmax - fmin + bmax - bmin + 2); err != nil {
			return 0, 0, false, false, err
		}

		if findMinimal || c < m.tooExpensive {
			continue
		}

		// Too costly: take the forward diagonal that went furthest, or the
		// backward one, whichever got closer to its end. The half on its
		// side is solved exactly, the other half may settle again.
		fxybest, fxbest := -1, 0
		for d := fmax; d >= fmin; d -= 2 {
			x := min(int(fd[o+d]), xlim)
			y := x - d
			if ylim < y {
				x, y = ylim+d, ylim
			}
			if fxybest < x+y {
				fxybest, fxbest = x+y, x
			}
		}
		bxybest, bxbest := math.MaxInt, 0
		for d := bmax; d >= bmin; d -= 2 {
			x := max(xoff, int(bd[o+d]))
			y := x - d
			if y < yoff {
				x, y = yoff+d, yoff
			}
			if x+y < bxybest {
				bxybest, bxbest = x+y, x
			}
		}
		if (xlim+ylim)-bxybest < fxybest-(xoff+yoff) {
			return fxbest, fxybest - fxbest, true, false, nil
		}
		return bxbest, bxybest - bxbest, false, true, nil
	}
}

// shiftBoundaries moves each run of changed lines as far down as lines that
// compare equal allow it, merging it with the runs it meets, then back up
// to end where a run of changes of the other file ends, if it can. A change
// among repeated lines then always lands at the same place.
func shiftBoundaries(equivs [2][]int32, changed [2][]bool) {
	for f := 0; f < 2; f++ {
		eq := equivs[f]
		n := len(eq)
		// Both flag slices get an unchanged line before and after, so that
		// the scans stop there.
		ch := make([]bool, n+2)
		copy(ch[1:], changed[f])
		other := make([]bool, len(changed[1-f])+2)
		copy(other[1:], changed[1-f])
		at := func(i int) bool { return ch[i+1] }
		set := func(i int, v bool) { ch[i+1] = v }
		oat := func(j int) bool { return other[j+1] }

		i, j := 0, 0
		for {
			// The next run of changes, and the matching point in the
			// other file.
			for i < n && !at(i) {
				for oat(j) {
					j++
				}
				j++
				i++
			}
			if i == n {
				break
			}
			start := i
			for i++; at(i); i++ {
			}
			for oat(j) {
				j++
			}
			var corresponding int
			for {
				runLength := i - start
				// Up, while the line before the run equals its last line.
				for start > 0 && eq[start-1] == eq[i-1] {
					start--
					set(start, true)
					i--
					set(i, false)
					for at(start - 1) {
						start--
					}
					for j--; oat(j); j-- {
					}
				}
				// Where the run last ended along a run of the other file;
				// n means nowhere.
				corresponding = n
				if oat(j - 1) {
					corresponding = i
				}
				// Down, while the first line of the run equals the line
				// after it.
				for i != n && eq[start] == eq[i] {
					set(start, false)
					start++
					set(i, true)
					i++
					for at(i) {
						i++
					}
					for j++; oat(j); j++ {
						corresponding = i
					}
				}
				if runLength == i-start {
					break
				}
			}
			// Back up to line up with a run of the other file.
			for corresponding < i {
				start--
				set(start, true)
				i--
				set(i, false)
				for j--; oat(j); j-- {
				}
			}
		}
		copy(changed[f], ch[1:n+1])
	}
}

// diffChange is a run of lines deleted from the first file and inserted
// from the second, at line0 and line1 (from zero).
type diffChange struct {
	line0, line1      int
	deleted, inserted int
	// ignore is set for a change that -B ignores.
	ignore bool
}

// changes lists the runs of changed lines.
func (r *diffResult) changes() []diffChange {
	var out []diffChange
	c0, c1 := r.changed[0], r.changed[1]
	i0, i1 := 0, 0
	for i0 < len(c0) || i1 < len(c1) {
		if (i0 < len(c0) && c0[i0]) || (i1 < len(c1) && c1[i1]) {
			ch := diffChange{line0: i0, line1: i1}
			for i0 < len(c0) && c0[i0] {
				i0++
			}
			for i1 < len(c1) && c1[i1] {
				i1++
			}
			ch.deleted, ch.inserted = i0-ch.line0, i1-ch.line1
			out = append(out, ch)
		}
		i0++
		i1++
	}
	return out
}
