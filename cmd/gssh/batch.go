package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"

	"gssh/internal/protocol"
)

type batchItem struct {
	Host    string                 `json:"host"`
	Session string                 `json:"session,omitempty"`
	Result  *protocol.ExecResult   `json:"result,omitempty"`
	Error   *protocol.ErrorPayload `json:"error,omitempty"`
}

// readBatchHosts loads one destination per line. Blank lines and # comments
// are ignored, making the file suitable for checked-in inventory lists.
func readBatchHosts(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var hosts []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line != "" {
			hosts = append(hosts, line)
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("host file %q contains no destinations", path)
	}
	return hosts, nil
}

func handleBatch(args []string) error {
	fs := newFlags("batch")
	file := fs.String("f", "", "Host file")
	parallel := fs.Int("parallel", 4, "Maximum concurrent hosts")
	raw := fs.Bool("raw", false, "Print raw results")
	fs.Bool("json", true, "JSON Lines output")
	var ssh sshFlags
	ssh.bind(fs)
	var env envFlags
	fs.Var(&env, "e", "KEY=VALUE")
	fs.Var(&env, "env", "KEY=VALUE")
	var params protocol.ExecParams
	fs.IntVar(&params.Timeout, "t", 0, "Command deadline")
	fs.StringVar(&params.Cwd, "cwd", "", "Working directory")
	outputFlags(fs, &params.OutputOptions)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" || *parallel < 1 || fs.NArg() == 0 {
		return fmt.Errorf("usage: gssh batch -f hosts [--parallel N] -- command")
	}
	if err := ssh.validate(fs); err != nil {
		return err
	}
	if err := validateTimeout(params.Timeout); err != nil {
		return err
	}
	if err := params.OutputOptions.Validate(); err != nil {
		return err
	}
	hosts, err := readBatchHosts(*file)
	if err != nil {
		return err
	}
	password, err := readPassword(ssh.passwordStdin)
	if err != nil {
		return err
	}
	params.Command = withEnv(joinCommandArgs(fs.Args()), env)
	failures := 0
	var outputErr error
	// Workers hand off finished hosts immediately. Neither goroutine count
	// nor buffered result memory scales with the size of the inventory.
	for item := range batchResults(hosts, *parallel, func(host string) batchItem {
		item := batchItem{Host: host}
		info, err := ssh.connect(host, "", password)
		if err == nil {
			item.Session = info.Name
			p := params
			p.Name, p.SessionID, p.TaskID = info.Name, info.SessionID, newTaskID()
			page, requestErr := requestPage(protocol.MsgSubmit, p, false, transferRPCDeadline(p.Timeout))
			if requestErr == nil {
				text := page.Text()
				item.Result = &text
				return item
			}
			err = submissionError(requestErr, p)
		}
		e := cliError(err)
		item.Error = &e
		return item
	}) {
		if item.Error != nil || item.Result.Status != protocol.Succeeded {
			failures++
		}
		if !*raw {
			if err := printJSON(item); err != nil {
				outputErr = err
			}
		} else if item.Error != nil {
			fmt.Fprintf(os.Stderr, "%s: %s\n", item.Host, item.Error.Message)
		} else {
			fmt.Printf("%s: %s\n%s", item.Host, item.Result.Status, item.Result.Stdout)
			fmt.Fprint(os.Stderr, item.Result.Stderr)
		}
	}
	if outputErr != nil {
		return outputErr
	}
	if failures > 0 {
		return fmt.Errorf("batch completed with %d/%d failures", failures, len(hosts))
	}
	return nil
}

func batchResults(hosts []string, parallel int, run func(string) batchItem) <-chan batchItem {
	in := make(chan string)
	out := make(chan batchItem)
	var wg sync.WaitGroup
	for range min(parallel, len(hosts)) {
		wg.Go(func() {
			for host := range in {
				out <- run(host)
			}
		})
	}
	go func() {
		for _, host := range hosts {
			in <- host
		}
		close(in)
		wg.Wait()
		close(out)
	}()
	return out
}
