package task

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gssh/internal/protocol"
)

// Both streams share a byte cursor. Segment boundaries count payload bytes,
// independent of packet sizes, JSON escaping or the number of stream switches.
// Each record is a big-endian length (high bit means stderr) followed by data.
const (
	segmentBytes  = 1 << 20
	maxSegments   = 32
	stderrFlag    = 1 << 31
	timestampFlag = 1 << 30
)

type outputLog struct {
	limits *limits
	size   int64
	dir    string
	file   *os.File
}

func (l *outputLog) path(index int64) string {
	return filepath.Join(l.dir, fmt.Sprintf("%016d.log", index))
}

func (l *outputLog) close() error {
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func (l *outputLog) append(info *protocol.TaskInfo, stderr bool, p []byte) error {
	for len(p) > 0 {
		pos := info.TotalBytes % segmentBytes
		if pos == 0 {
			if err := l.close(); err != nil {
				return err
			}
			index := info.TotalBytes / segmentBytes
			if index >= maxSegments {
				if err := l.remove(l.path(index - maxSegments)); err != nil {
					return err
				}
				info.FirstOffset += segmentBytes
			}
			f, err := os.OpenFile(l.path(index), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			l.file = f
		}
		n := min(len(p), segmentBytes-int(pos))
		header := uint32(n)
		if stderr {
			header |= stderrFlag
		}
		data := make([]byte, 12+n)
		binary.BigEndian.PutUint32(data, header|timestampFlag)
		binary.BigEndian.PutUint64(data[4:], uint64(time.Now().UnixMilli()))
		copy(data[12:], p[:n])
		if !l.limits.reserve(int64(len(data))) {
			return fmt.Errorf("log quota exhausted")
		}
		l.size += int64(len(data))
		written, err := l.file.Write(data)
		if err != nil {
			l.release(int64(len(data) - written))
			return err
		}
		info.TotalBytes += int64(n)
		p = p[n:]
	}
	return nil
}

// readSegment only exposes complete records, including after a daemon crash.
func (l *outputLog) readSegment(index, start, end int64, page *protocol.Page, opts protocol.OutputOptions) (int64, error) {
	pos := index * segmentBytes
	data, err := os.ReadFile(l.path(index))
	if err != nil {
		return pos, err
	}
	for len(data) > 0 && pos < end {
		if len(data) < 4 {
			return pos, io.ErrUnexpectedEOF
		}
		header := binary.BigEndian.Uint32(data)
		n := int64(header &^ (stderrFlag | timestampFlag))
		data = data[4:]
		var stamp int64
		if header&timestampFlag != 0 {
			if len(data) < 8 {
				return pos, io.ErrUnexpectedEOF
			}
			stamp = int64(binary.BigEndian.Uint64(data))
			data = data[8:]
		} else if page != nil {
			stamp = page.CreatedAt.UnixMilli()
		}
		if n == 0 || n > int64(len(data)) || pos+n > (index+1)*segmentBytes {
			return pos, io.ErrUnexpectedEOF
		}
		if page != nil && pos+n > start && (opts.Since == 0 || stamp >= opts.Since) {
			part := data[max(0, start-pos):min(n, end-pos)]
			if header&stderrFlag != 0 {
				if opts.StreamName != "stdout" {
					page.Stderr = append(page.Stderr, part...)
				}
			} else {
				if opts.StreamName != "stderr" {
					page.Stdout = append(page.Stdout, part...)
				}
			}
		}
		pos += n
		data = data[n:]
	}
	return pos, nil
}

func (l *outputLog) recover(info *protocol.TaskInfo) error {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	var first, last int64 = -1, -1
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		i, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".log"), 10, 64)
		if err != nil || i < 0 || i > 1<<42 {
			continue
		}
		if first < 0 || i < first {
			first = i
		}
		last = max(i, last)
	}
	if last < 0 {
		return nil
	}
	info.FirstOffset = first * segmentBytes
	info.TotalBytes, err = l.readSegment(last, 0, (last+1)*segmentBytes, nil, protocol.OutputOptions{})
	return err
}

func tailLines(b []byte, n int) []byte {
	if n <= 0 {
		return b
	}
	for i := len(b) - 2; i >= 0; i-- {
		if b[i] == '\n' {
			n--
			if n == 0 {
				return b[i+1:]
			}
		}
	}
	return b
}

func (l *outputLog) page(info protocol.TaskInfo, opts protocol.OutputOptions) (protocol.Page, error) {
	if err := opts.Validate(); err != nil {
		return protocol.Page{}, err
	}
	limit := int64(opts.MaxOutput)
	if limit == 0 {
		limit = protocol.DefaultOutput
	}
	end := info.TotalBytes
	start := max(info.FirstOffset, end-limit)
	if opts.Grep != "" || opts.StreamName != "" || opts.Since != 0 {
		start = info.FirstOffset
	}
	if opts.Offset != nil {
		start = *opts.Offset
		if start < info.FirstOffset {
			return protocol.Page{}, protocol.Errorf(protocol.LogExpired, "log expired, earliest available offset is %d", info.FirstOffset)
		}
		if start > end {
			return protocol.Page{}, protocol.Errorf(protocol.InvalidParams, "offset exceeds total bytes (%d)", end)
		}
		end = min(end, start+limit)
	}
	page := protocol.Page{PageInfo: protocol.PageInfo{TaskInfo: info, Offset: start, NextOffset: end}}
	for i := start / segmentBytes; i*segmentBytes < end && start < end; i++ {
		pos, err := l.readSegment(i, start, end, &page, opts)
		if err != nil {
			return protocol.Page{}, err
		}
		if pos < min(end, (i+1)*segmentBytes) {
			return protocol.Page{}, io.ErrUnexpectedEOF
		}
	}
	if err := filterPage(&page, opts, int(limit)); err != nil {
		return protocol.Page{}, err
	}
	return page, nil
}
