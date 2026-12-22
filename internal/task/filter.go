package task

import (
	"bytes"
	"regexp"

	"gssh/internal/protocol"
)

// Select lines in place. Remember only the starts of the previous context
// lines. A second match can overlap a previously emitted context window.
func grepLines(data []byte, re *regexp.Regexp, context int) []byte {
	starts := make([]int, context+1)
	written, last, through := 0, 0, -1
	for line, start := 0, 0; start < len(data); line++ {
		starts[line%len(starts)] = start
		size := bytes.IndexByte(data[start:], '\n')
		end := len(data)
		if size >= 0 {
			end = start + size + 1
		}
		from := start
		if re.Match(bytes.TrimSuffix(data[start:end], []byte("\n"))) {
			from = starts[max(0, line-context)%len(starts)]
			through = line + context
		}
		if line <= through {
			from = max(from, last)
			written += copy(data[written:], data[from:end])
			last = end
		}
		start = end
	}
	return data[:written]
}

func filterPage(p *protocol.Page, o protocol.OutputOptions, limit int) error {
	if o.Grep != "" {
		re, err := regexp.Compile(o.Grep)
		if err != nil {
			return protocol.Errorf(protocol.InvalidParams, "invalid grep: %v", err)
		}
		p.Stdout = grepLines(p.Stdout, re, o.Context)
		p.Stderr = grepLines(p.Stderr, re, o.Context)
	}
	p.Stdout = tailLines(p.Stdout, o.Tail)
	p.Stderr = tailLines(p.Stderr, o.Tail)
	// Share the result budget, giving unused capacity to the other stream.
	if len(p.Stdout)+len(p.Stderr) > limit {
		n := min(len(p.Stdout), max(limit/2, limit-len(p.Stderr)))
		p.Stdout = p.Stdout[len(p.Stdout)-n:]
		p.Stderr = p.Stderr[len(p.Stderr)-(limit-n):]
	}
	p.OutputTruncated = p.RemoteTruncated || p.LogError != "" || int64(len(p.Stdout)+len(p.Stderr)) < p.TotalBytes
	return nil
}

// Concurrent whole-history searches can each examine up to 32 MiB.
var searches = make(chan struct{}, 2)
