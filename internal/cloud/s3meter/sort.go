package s3meter

import (
	"bufio"
	"cmp"
	"container/heap"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
)

// sortRun is how many rows of an archive stay in memory. Only the tests change it.
var sortRun = 200_000

// sorter puts the rows of an archive in ascending event ID order, whatever their number: full runs go to private
// temporary files in dir and are merged. next refuses an ID that comes twice.
type sorter[T any] struct {
	dir   string
	id    func(T) string
	run   []T
	files []*os.File
	runs  runHeap[T]
	last  string
	count int
}

func (s *sorter[T]) add(v T) error {
	s.count++
	if s.run = append(s.run, v); len(s.run) < sortRun {
		return nil
	}
	f, err := os.CreateTemp(s.dir, ".s3-sort-*")
	if err != nil {
		return err
	}
	s.files = append(s.files, f)
	// The open file needs no name: an interrupted command leaves nothing behind.
	if err := os.Remove(f.Name()); err != nil {
		return err
	}
	s.sortRun()
	w := bufio.NewWriterSize(f, 1<<20)
	enc := json.NewEncoder(w)
	for i := range s.run {
		if err := enc.Encode(s.run[i]); err != nil {
			return err
		}
	}
	clear(s.run)
	s.run = s.run[:0]
	return w.Flush()
}

func (s *sorter[T]) sortRun() {
	slices.SortFunc(s.run, func(a, b T) int { return cmp.Compare(s.id(a), s.id(b)) })
}

func (s *sorter[T]) close() {
	for _, f := range s.files {
		f.Close()
	}
}

// merge ends the adding; next works from then on.
func (s *sorter[T]) merge() error {
	s.sortRun()
	i := 0
	sources := []func(*T) error{func(v *T) error {
		if i == len(s.run) {
			return io.EOF
		}
		*v = s.run[i]
		i++
		return nil
	}}
	for _, f := range s.files {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<16))
		sources = append(sources, func(v *T) error { return dec.Decode(v) })
	}
	for _, read := range sources {
		r := &sortedRun[T]{read: read}
		if ok, err := s.advance(r); err != nil {
			return err
		} else if ok {
			s.runs = append(s.runs, r)
		}
	}
	heap.Init(&s.runs)
	return nil
}

func (s *sorter[T]) advance(r *sortedRun[T]) (bool, error) {
	var v T
	if err := r.read(&v); err == io.EOF {
		return false, nil
	} else if err != nil {
		return false, err
	}
	r.row, r.id = v, s.id(v)
	return true, nil
}

func (s *sorter[T]) next() (T, bool, error) {
	var none T
	if len(s.runs) == 0 {
		return none, false, nil
	}
	r := s.runs[0]
	v, id := r.row, r.id
	if id <= s.last {
		return none, false, errors.New("an event ID is empty or comes twice")
	}
	s.last = id
	ok, err := s.advance(r)
	if err != nil {
		return none, false, err
	}
	if ok {
		heap.Fix(&s.runs, 0)
	} else {
		heap.Pop(&s.runs)
	}
	return v, true, nil
}

type sortedRun[T any] struct {
	read func(*T) error
	row  T
	id   string
}

type runHeap[T any] []*sortedRun[T]

func (h runHeap[T]) Len() int           { return len(h) }
func (h runHeap[T]) Less(i, j int) bool { return h[i].id < h[j].id }
func (h runHeap[T]) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *runHeap[T]) Push(x any)        { *h = append(*h, x.(*sortedRun[T])) }
func (h *runHeap[T]) Pop() any {
	old := *h
	r := old[len(old)-1]
	*h = old[:len(old)-1]
	return r
}
