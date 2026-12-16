package standards

import "strings"

const windowSize = 6

type occurrence struct {
	file  string
	start int
}
type window struct {
	first  string
	shared bool
	hits   []occurrence
}
type duplicateIndex struct {
	windows map[[windowSize]string]*window
}

func newIndex() *duplicateIndex {
	return &duplicateIndex{windows: make(map[[windowSize]string]*window)}
}

func (idx *duplicateIndex) add(file string, body []byte, target bool) {
	var key [windowSize]string
	n := 0
	for raw := range strings.SplitSeq(string(body), "\n") {
		line := strings.Join(strings.Fields(raw), " ")
		if line == "" {
			continue
		}
		copy(key[:], key[1:])
		key[windowSize-1] = line
		n++
		if n < windowSize {
			continue
		}
		w := idx.windows[key]
		if w == nil {
			if !target {
				continue
			}
			w = &window{first: file}
			idx.windows[key] = w
		}
		if w.first != file {
			w.shared = true
		}
		if target {
			w.hits = append(w.hits, occurrence{file, n - windowSize})
		}
	}
}

// Count the union of matching ranges so overlapping windows and multiple
// matching peers never charge a line more than once.
func (idx *duplicateIndex) counts() counts {
	seen := map[occurrence]bool{}
	result := counts{}
	for _, w := range idx.windows {
		if !w.shared {
			continue
		}
		for _, hit := range w.hits {
			for i := 0; i < windowSize; i++ {
				if !seen[hit] {
					seen[hit] = true
					result[hit.file]++
				}
				hit.start++
			}
		}
	}
	return result
}
