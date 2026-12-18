package cx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

type rpcEnvelope struct {
	ID     any             `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// callCodexAppServer runs a request with the saved credentials for one account.
func callCodexAppServer(ctx context.Context, p paths, a Account, method string, params, result any) error {
	if _, err := exec.LookPath("codex"); err != nil {
		return errors.New("codex executable not found")
	}
	cmd := exec.CommandContext(ctx, "codex", "app-server")
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "CODEX_HOME="+p.accountDir(a.ID))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	defer stop()

	enc := json.NewEncoder(stdin)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1024), 4*1024*1024)
	if err := enc.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "cx", "title": "cx", "version": Version}}}); err != nil {
		return err
	}
	if _, err := readResponse(scanner, 1); err != nil {
		return fmt.Errorf("app-server initialize: %w", err)
	}
	if err := enc.Encode(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return err
	}
	if err := enc.Encode(map[string]any{"id": 2, "method": method, "params": params}); err != nil {
		return err
	}
	env, err := readResponse(scanner, 2)
	if err != nil {
		stop()
		msg := stderr.String()
		if len(msg) > 240 {
			msg = msg[len(msg)-240:]
		}
		if msg != "" {
			return fmt.Errorf("%w (%s)", err, msg)
		}
		return err
	}
	if err := json.Unmarshal(env.Result, result); err != nil {
		return fmt.Errorf("decode %s response: %w", method, err)
	}
	return nil
}

func readResponse(scanner *bufio.Scanner, id int) (rpcEnvelope, error) {
	for scanner.Scan() {
		var e rpcEnvelope
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		if !sameID(e.ID, id) {
			continue
		}
		if e.Error != nil {
			return e, fmt.Errorf("%d: %s", e.Error.Code, e.Error.Message)
		}
		return e, nil
	}
	if err := scanner.Err(); err != nil {
		return rpcEnvelope{}, err
	}
	return rpcEnvelope{}, io.EOF
}

func sameID(v any, want int) bool {
	switch x := v.(type) {
	case float64:
		return int(x) == want
	case json.Number:
		n, _ := x.Int64()
		return int(n) == want
	case string:
		n, _ := strconv.Atoi(x)
		return n == want
	}
	return false
}
