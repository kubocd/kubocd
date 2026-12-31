/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package archiveio

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
)

const (
	// compressedOverheadBytes provides headroom above StreamSize for small
	// archives with gzip headers, framing, or incompressible payloads.
	compressedOverheadBytes int64 = 4 << 20
	// maxZeroOutputCompressed bounds compressed bytes consumed without producing
	// any uncompressed tar bytes, stopping empty-member gzip floods while
	// keeping RFC 1952 multistream support enabled.
	maxZeroOutputCompressed int64 = 1 << 20
)

func maxCompressedBytes(streamSize int64) int64 {
	if streamSize <= 0 {
		return 0
	}
	doubled := int64(math.MaxInt64)
	if streamSize <= math.MaxInt64/2 {
		doubled = streamSize * 2
	}
	withOverhead := int64(math.MaxInt64)
	if streamSize <= math.MaxInt64-compressedOverheadBytes {
		withOverhead = streamSize + compressedOverheadBytes
	}
	return max(doubled, withOverhead)
}

type Reader struct {
	ctx         context.Context
	gzip        *gzip.Reader
	tar         *tar.Reader
	stream      *streamReader
	budget      budget
	directories map[string]bool
	current     *tar.Header
	done        bool
	failure     error
}

func New(input io.Reader, options ...*Limits) (*Reader, error) {
	return NewWithContext(context.Background(), input, options...)
}

func NewWithContext(ctx context.Context, input io.Reader, options ...*Limits) (*Reader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limits, err := resolve(options)
	if err != nil {
		return nil, err
	}
	cr := &compressedReader{
		ctx:       ctx,
		input:     input,
		disabled:  limits.Disabled,
		maxTotal:  maxCompressedBytes(limits.StreamSize),
		maxUnprod: maxZeroOutputCompressed,
	}
	gz, err := gzip.NewReader(cr)
	if err != nil {
		return nil, archiveError(err)
	}
	r := &Reader{ctx: ctx, gzip: gz, budget: budget{limits: limits}, directories: make(map[string]bool)}
	r.stream = &streamReader{ctx: ctx, input: gz, compressed: cr, budget: &r.budget, requireEnd: true}
	r.tar = tar.NewReader(r.stream)
	return r, nil
}

func archiveError(err error) error {
	if err == nil || errors.Is(err, ErrLimit) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("read archive: %w", err)
}

func (r *Reader) Close() error { return r.gzip.Close() }

func (r *Reader) Next() (*tar.Header, error) {
	if r.failure != nil {
		return nil, r.failure
	}
	if r.done {
		return nil, io.EOF
	}
	h, err := r.tar.Next()
	if err == io.EOF {
		if err = r.finish(); err != nil {
			r.failure = err
			return nil, err
		}
		r.done = true
		return nil, io.EOF
	}
	if err != nil {
		r.failure = archiveError(err)
		return nil, r.failure
	}
	if err = r.account(h); err != nil {
		r.failure = err
		return nil, err
	}
	r.current = h
	return h, nil
}

func (r *Reader) account(h *tar.Header) error {
	if err := r.budget.reserveContent(h.Size); err != nil {
		return err
	}
	if err := r.budget.reserveEntries(1); err != nil {
		return err
	}
	if r.budget.limits.Disabled {
		return nil
	}
	if len(h.Name) > MaxPathBytes {
		return &limitError{message: fmt.Sprintf("archive entry path exceeds %d bytes", MaxPathBytes)}
	}
	name := path.Clean(h.Name)
	for dir := parentTarDir(name); dir != "." && dir != "/" && !r.directories[dir]; dir = parentTarDir(dir) {
		if err := r.budget.reserveEntries(1); err != nil {
			return err
		}
		r.directories[dir] = true
	}
	if h.Typeflag == tar.TypeDir {
		r.directories[name] = true
	}
	return nil
}

func (r *Reader) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := r.tar.Read(p)
	if err != nil && err != io.EOF {
		return n, archiveError(err)
	}
	return n, err
}

func (r *Reader) CopyMetadata(out io.Writer) error {
	if err := r.budget.reserveMetadata(r.current.Size); err != nil {
		return err
	}
	_, err := io.Copy(out, r)
	return err
}

func (r *Reader) ReserveListing(n int64) error { return r.budget.reserveListing(n) }

// Stats summarizes cumulative bytes and entries consumed by a Reader.
type Stats struct {
	StreamBytes  int64
	ContentBytes int64
	Entries      int64
}

// Stats returns the stream bytes, content bytes, and entry count consumed so far.
func (r *Reader) Stats() Stats {
	return Stats{
		StreamBytes:  r.budget.stream,
		ContentBytes: r.budget.content,
		Entries:      r.budget.entries,
	}
}

func (r *Reader) finish() error {
	r.stream.requireEnd = false
	var buf [32768]byte
	for {
		n, err := r.stream.Read(buf[:])
		for _, b := range buf[:n] {
			if b != 0 {
				return fmt.Errorf("archive has data after its end marker")
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return archiveError(err)
		}
	}
}

type compressedReader struct {
	ctx          context.Context
	input        io.Reader
	disabled     bool
	maxTotal     int64
	maxUnprod    int64
	total        int64
	unproductive int64
}

func (r *compressedReader) noteOutput() {
	r.unproductive = 0
}

func (r *compressedReader) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !r.disabled {
		if r.maxTotal > 0 {
			remaining := r.maxTotal - r.total
			if remaining < 0 {
				return 0, &limitError{message: fmt.Sprintf("archive compressed stream exceeds %d bytes", r.maxTotal)}
			}
			if int64(len(p)) > remaining+1 {
				p = p[:remaining+1]
			}
		}
		if r.maxUnprod > 0 {
			remaining := r.maxUnprod - r.unproductive
			if remaining < 0 {
				return 0, &limitError{message: fmt.Sprintf("archive compressed stream produced no output after %d bytes", r.maxUnprod)}
			}
			if int64(len(p)) > remaining+1 {
				p = p[:remaining+1]
			}
		}
	}
	n, err := r.input.Read(p)
	if !r.disabled && n > 0 {
		if r.maxTotal > 0 && int64(n) > r.maxTotal-r.total {
			r.total = r.maxTotal
			return 0, &limitError{message: fmt.Sprintf("archive compressed stream exceeds %d bytes", r.maxTotal)}
		}
		r.total += int64(n)
		if r.maxUnprod > 0 && int64(n) > r.maxUnprod-r.unproductive {
			r.unproductive = r.maxUnprod
			return 0, &limitError{message: fmt.Sprintf("archive compressed stream produced no output after %d bytes", r.maxUnprod)}
		}
		r.unproductive += int64(n)
	}
	return n, err
}

type streamReader struct {
	ctx        context.Context
	input      io.Reader
	compressed *compressedReader
	budget     *budget
	requireEnd bool
	pending    error
}

func (r *streamReader) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending != nil {
		err := r.pending
		if err == io.EOF && r.requireEnd {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	if !r.budget.limits.Disabled {
		remaining := r.budget.limits.StreamSize - r.budget.stream
		if int64(len(p)) > remaining+1 {
			p = p[:remaining+1]
		}
	}
	n, err := r.input.Read(p)
	if n > 0 && r.compressed != nil {
		r.compressed.noteOutput()
	}
	if limitErr := r.budget.reserveStream(int64(n)); limitErr != nil {
		return 0, limitErr
	}
	// tar accepts a physical EOF without its two zero blocks, so only its own end marker may end Next.
	if n > 0 {
		r.pending = err
		return n, nil
	}
	if err == io.EOF && r.requireEnd {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func ReadMetadata(input io.Reader, size int64, options ...*Limits) ([]byte, error) {
	limits, err := resolve(options)
	if err != nil {
		return nil, err
	}
	b := &budget{limits: limits}
	if err := b.reserve(&b.metadata, size, limits.MetadataSize, "archive metadata exceeds %d bytes"); err != nil {
		return nil, err
	}
	b.metadata = 0
	var out bytes.Buffer
	var buf [32768]byte
	for {
		p := buf[:]
		if !limits.Disabled {
			remaining := limits.MetadataSize - b.metadata
			if int64(len(p)) > remaining+1 {
				p = p[:remaining+1]
			}
		}
		n, err := input.Read(p)
		if limitErr := b.reserve(&b.metadata, int64(n), limits.MetadataSize, "archive metadata exceeds %d bytes"); limitErr != nil {
			return nil, limitErr
		}
		_, _ = out.Write(p[:n])
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}
