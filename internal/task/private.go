package task

import "gssh/internal/protocol"

// Sensitive foreground output is available only to the original request.
// Keep a ring of bytes and a stream flag per byte.
type privateLog struct {
	data   []byte
	stderr []bool
}

func (l *privateLog) append(info *protocol.TaskInfo, stderr bool, p []byte) {
	for _, b := range p {
		i := info.TotalBytes % int64(len(l.data))
		l.data[i], l.stderr[i] = b, stderr
		info.TotalBytes++
	}
	info.FirstOffset = max(0, info.TotalBytes-int64(len(l.data)))
}

func (j *Job) TakePrivate(opts protocol.OutputOptions) protocol.Page {
	j.mu.Lock()
	defer j.mu.Unlock()
	info := j.info
	p := protocol.Page{PageInfo: protocol.PageInfo{TaskInfo: info, Offset: info.FirstOffset, NextOffset: info.TotalBytes}}
	l := j.private
	for k := info.FirstOffset; k < info.TotalBytes; k++ {
		i := k % int64(len(l.data))
		if l.stderr[i] {
			p.Stderr = append(p.Stderr, l.data[i])
		} else {
			p.Stdout = append(p.Stdout, l.data[i])
		}
	}
	p.Stdout = tailLines(p.Stdout, opts.Tail)
	p.Stderr = tailLines(p.Stderr, opts.Tail)
	p.OutputTruncated = int64(len(p.Stdout)+len(p.Stderr)) != info.TotalBytes
	return p
}

func (j *Job) DropPrivate() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.private != nil {
		clear(j.private.data)
		j.private = nil
	}
	j.info.FirstOffset = j.info.TotalBytes
}
