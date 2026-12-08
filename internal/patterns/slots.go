package patterns

import (
	"fmt"
	"sort"
	"strings"

	"github.com/garimatanejaa/quell/internal/mask"
)

// Slot counts the values seen at one placeholder of a pattern, such as
// the user ID in "payment failed for user <num>". It answers "is this
// one user, or everyone?".
type Slot struct {
	// Index is the placeholder's position among the pattern's
	// placeholders, counting from 0.
	Index int `json:"index"`
	// Name is the word just before the placeholder ("user"), or the kind
	// when there is none.
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Values counts each distinct value, up to MaxSlotValues of them.
	Values map[string]int `json:"values"`
	// Other counts values seen after Values was full.
	Other int `json:"other,omitempty"`
	// Seen is how many values this slot has counted.
	Seen int `json:"seen"`
}

// MaxSlotValues caps the distinct values kept per slot.
const MaxSlotValues = 50

// tracked are the kinds worth breaking down. Times always differ, and
// secrets are never kept.
var tracked = map[string]bool{"num": true, "hex": true, "uuid": true, "ip": true, "email": true, "date": true}

func (s *Slot) add(v string) {
	s.Seen++
	if _, ok := s.Values[v]; ok || len(s.Values) < MaxSlotValues {
		s.Values[v]++
		return
	}
	s.Other++
}

// observeValues counts the values of one line into its pattern's slots.
// masked is the masked line and rest the part of it the pattern is made
// from (masked without its timestamp and level prefix).
func (p *Pattern) observeValues(original, masked, rest string) {
	vs := mask.Values(original, masked)
	if len(vs) == 0 {
		return
	}
	skip := len(masked) - len(rest) // placeholders before this are prefix
	idx := 0
	for _, v := range vs {
		if v.At < skip {
			continue
		}
		i := idx
		idx++
		if !tracked[v.Kind] {
			continue
		}
		s := p.slot(i, v.Kind, rest, v.At-skip)
		if s != nil {
			s.add(v.Text)
		}
	}
}

// slot finds or creates the slot for placeholder i. at is the
// placeholder's offset in rest, used to name a new slot.
func (p *Pattern) slot(i int, kind, rest string, at int) *Slot {
	for j := range p.Slots {
		if p.Slots[j].Index == i {
			if p.Slots[j].Kind != kind {
				return nil // a different kind of value here; don't mix them
			}
			return &p.Slots[j]
		}
	}
	p.Slots = append(p.Slots, Slot{Index: i, Name: slotName(rest, at, kind), Kind: kind, Values: map[string]int{}})
	sort.Slice(p.Slots, func(a, b int) bool { return p.Slots[a].Index < p.Slots[b].Index })
	for j := range p.Slots {
		if p.Slots[j].Index == i {
			return &p.Slots[j]
		}
	}
	return nil
}

// slotName returns the word right before offset at in s: "user" for
// "user <num>", "id" for "id=<num>", "users" for "/users/<num>".
func slotName(s string, at int, kind string) string {
	end := at
	for end > 0 && strings.ContainsRune(" =:#/[(\"'", rune(s[end-1])) {
		end--
	}
	start := end
	for start > 0 && isNameChar(s[start-1]) {
		start--
	}
	if start == end || s[start] == '<' || (end < len(s) && s[end] == '>') {
		return kind
	}
	return s[start:end]
}

func isNameChar(c byte) bool {
	return c == '_' || c == '-' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// MaxBreakdownLines caps how many slots Breakdown describes, so a pattern
// with many fields stays short.
const MaxBreakdownLines = 3

// Breakdown describes the slots worth showing, one line each, such as
// "user: 42 (300×), 17 (12×)", most concentrated first, at most
// MaxBreakdownLines of them. Slots where no value stands out come last.
// Patterns seen fewer than 2 times have nothing to break down.
func (p *Pattern) Breakdown() []string {
	type vc struct {
		v string
		n int
	}
	type line struct {
		text  string
		share float64
	}
	var lines []line
	for _, s := range p.Slots {
		if s.Seen < 2 {
			continue
		}
		var top []vc
		for v, n := range s.Values {
			top = append(top, vc{v, n})
		}
		sort.Slice(top, func(i, j int) bool {
			if top[i].n != top[j].n {
				return top[i].n > top[j].n
			}
			return top[i].v < top[j].v
		})
		share := float64(top[0].n) / float64(s.Seen)
		switch {
		case top[0].n == 1:
			lines = append(lines, line{fmt.Sprintf("%s: all different (%s values)", s.Name, distinct(s)), 0})
			continue
		case share < 0.2:
			// No value stands out, so listing the top few would mislead.
			lines = append(lines, line{fmt.Sprintf("%s: spread over %s values, none above 20%%", s.Name, distinct(s)), 0})
			continue
		}
		var parts []string
		shown := 0
		for i, t := range top {
			if i == 3 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s (%d×)", t.v, t.n))
			shown += t.n
		}
		text := s.Name + ": " + strings.Join(parts, ", ")
		if rest := s.Seen - shown; rest > 0 {
			text += fmt.Sprintf(", %d× other", rest)
		}
		lines = append(lines, line{text, share})
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].share > lines[j].share })
	if len(lines) > MaxBreakdownLines {
		lines = lines[:MaxBreakdownLines]
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.text
	}
	return out
}

func distinct(s Slot) string {
	if s.Other > 0 {
		return fmt.Sprintf("%d+", len(s.Values))
	}
	return fmt.Sprint(len(s.Values))
}

func copySlots(in []Slot) []Slot {
	if in == nil {
		return nil
	}
	out := make([]Slot, len(in))
	for i, s := range in {
		out[i] = s
		out[i].Values = make(map[string]int, len(s.Values))
		for k, v := range s.Values {
			out[i].Values[k] = v
		}
	}
	return out
}
