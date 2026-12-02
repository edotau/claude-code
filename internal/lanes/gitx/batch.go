package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

const maxBatchStderrBytes = 64 << 10

var errBatchClosed = errors.New("gitx: batch process closed")

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rem := maxBatchStderrBytes - b.buf.Len(); rem > 0 {
		b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type batchProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr syncBuffer
}

func startBatchProc(ctx context.Context, dir string, readOnly bool, args ...string) (*batchProc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := New(dir).Command(ctx, readOnly, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	p := &batchProc{cmd: cmd, stdin: stdin, stdout: bufio.NewReaderSize(stdout, 64<<10)}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	return p, nil
}

func (p *batchProc) wrapErr(prefix string, err error) error {
	if s := strings.TrimSpace(p.stderr.String()); s != "" {
		return fmt.Errorf("%s: %w: %s", prefix, err, s)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func (p *batchProc) close() error {
	_ = p.stdin.Close()
	return p.cmd.Wait()
}

type mergeTreeReq struct {
	base, ours, theirs string
	reply              chan mergeTreeResp
}

type mergeTreeResp struct {
	res MergeTreeResult
	err error
}

// MergeTreeBatch owns a long-lived git merge-tree --write-tree --stdin -z --name-only worker process.
type MergeTreeBatch struct {
	reqs      chan mergeTreeReq
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// NewMergeTreeBatch starts a persistent git merge-tree --stdin worker in dir.
func NewMergeTreeBatch(ctx context.Context, dir string) (*MergeTreeBatch, error) {
	proc, err := startBatchProc(ctx, dir, false, "merge-tree", "--write-tree", "--stdin", "-z", "--name-only")
	if err != nil {
		return nil, err
	}
	b := &MergeTreeBatch{
		reqs: make(chan mergeTreeReq),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go b.loop(proc)
	return b, nil
}

// Check submits one 3-way merge check to the worker process.
func (b *MergeTreeBatch) Check(ctx context.Context, base, ours, theirs string) (MergeTreeResult, error) {
	if err := validateBatchArg(true, base, ours, theirs); err != nil {
		return MergeTreeResult{}, err
	}
	req := mergeTreeReq{base: base, ours: ours, theirs: theirs, reply: make(chan mergeTreeResp, 1)}
	select {
	case <-ctx.Done():
		return MergeTreeResult{}, ctx.Err()
	case <-b.stop:
		return MergeTreeResult{}, errBatchClosed
	case <-b.done:
		return MergeTreeResult{}, errBatchClosed
	case b.reqs <- req:
	}
	select {
	case <-ctx.Done():
		return MergeTreeResult{}, ctx.Err()
	case resp := <-req.reply:
		return resp.res, resp.err
	case <-b.done:
		return MergeTreeResult{}, errBatchClosed
	}
}

// Close shuts down the worker process and waits for it to exit.
func (b *MergeTreeBatch) Close() error {
	b.closeOnce.Do(func() {
		close(b.stop)
		<-b.done
	})
	return b.closeErr
}

func (b *MergeTreeBatch) loop(p *batchProc) {
	defer func() {
		b.closeErr = p.close()
		close(b.done)
	}()
	for {
		select {
		case <-b.stop:
			return
		case req := <-b.reqs:
			res, err := handleMergeTreeReq(p, req)
			req.reply <- mergeTreeResp{res: res, err: err}
			if err != nil {
				return
			}
		}
	}
}

func handleMergeTreeReq(p *batchProc, req mergeTreeReq) (MergeTreeResult, error) {
	line := req.ours + " " + req.theirs + "\n"
	if req.base != "" {
		line = req.base + " -- " + line
	}
	if _, err := io.WriteString(p.stdin, line); err != nil {
		return MergeTreeResult{}, p.wrapErr("git merge-tree --stdin write", err)
	}
	res, err := readMergeTreeBatchRecord(p.stdout)
	if err != nil {
		return MergeTreeResult{}, p.wrapErr("git merge-tree --stdin read", err)
	}
	return res, nil
}

func readMergeTreeBatchRecord(r *bufio.Reader) (MergeTreeResult, error) {
	status, err := readNULField(r)
	if err != nil {
		return MergeTreeResult{}, err
	}
	treeOID, err := readNULField(r)
	if err != nil {
		return MergeTreeResult{}, err
	}
	switch status {
	case "1":
		if _, err := readNULField(r); err != nil { // end-of-merge NUL
			return MergeTreeResult{}, err
		}
		return MergeTreeResult{Clean: true, TreeOID: treeOID}, nil
	case "0":
		conflicts, err := readConflictPathsAndMessages(r)
		if err != nil {
			return MergeTreeResult{}, err
		}
		return MergeTreeResult{Clean: false, TreeOID: treeOID, Conflicts: conflicts}, nil
	default:
		return MergeTreeResult{}, fmt.Errorf("unexpected merge-tree status %q", status)
	}
}

func readConflictPathsAndMessages(r *bufio.Reader) ([]string, error) {
	var conflicts []string
	for {
		path, err := readNULField(r)
		if err != nil {
			return nil, err
		}
		if path == "" {
			break
		}
		conflicts = append(conflicts, path)
	}
	for {
		countStr, err := readNULField(r)
		if err != nil {
			return nil, err
		}
		if countStr == "" {
			return conflicts, nil
		}
		if err := skipMessageRecord(r, countStr); err != nil {
			return nil, err
		}
	}
}

func skipMessageRecord(r *bufio.Reader, countStr string) error {
	n, err := strconv.Atoi(countStr)
	if err != nil || n < 0 {
		return fmt.Errorf("invalid message path count %q", countStr)
	}
	for range n + 2 { // n paths + conflict-type + conflict-message
		if _, err := readNULField(r); err != nil {
			return err
		}
	}
	return nil
}

func readNULField(r *bufio.Reader) (string, error) {
	raw, err := r.ReadBytes(0)
	if err != nil {
		return "", err
	}
	return string(raw[:len(raw)-1]), nil
}

func validateBatchArg(rejectSpace bool, vals ...string) error {
	for _, v := range vals {
		if strings.ContainsAny(v, "\n\r\x00") || (rejectSpace && strings.IndexFunc(v, unicode.IsSpace) >= 0) {
			return fmt.Errorf("gitx: invalid batch input %q", v)
		}
	}
	return nil
}

type catFileReq struct {
	rev   string
	reply chan catFileResp
}

type catFileResp struct {
	oid, typ string
	size     int64
	exists   bool
	err      error
}

// CatFileBatch owns a long-lived git cat-file --batch-check worker process.
type CatFileBatch struct {
	reqs      chan catFileReq
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// NewCatFileBatch starts a persistent git cat-file --batch-check worker in dir.
func NewCatFileBatch(ctx context.Context, dir string) (*CatFileBatch, error) {
	proc, err := startBatchProc(ctx, dir, true, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	b := &CatFileBatch{
		reqs: make(chan catFileReq),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go b.loop(proc)
	return b, nil
}

// Check queries the object metadata for rev on the persistent cat-file worker.
func (b *CatFileBatch) Check(ctx context.Context, rev string) (oid, typ string, size int64, exists bool, err error) {
	if err := validateBatchArg(false, rev); err != nil {
		return "", "", 0, false, err
	}
	req := catFileReq{rev: rev, reply: make(chan catFileResp, 1)}
	select {
	case <-ctx.Done():
		return "", "", 0, false, ctx.Err()
	case <-b.stop:
		return "", "", 0, false, errBatchClosed
	case <-b.done:
		return "", "", 0, false, errBatchClosed
	case b.reqs <- req:
	}
	select {
	case <-ctx.Done():
		return "", "", 0, false, ctx.Err()
	case resp := <-req.reply:
		return resp.oid, resp.typ, resp.size, resp.exists, resp.err
	case <-b.done:
		return "", "", 0, false, errBatchClosed
	}
}

// Close shuts down the worker process and waits for it to exit.
func (b *CatFileBatch) Close() error {
	b.closeOnce.Do(func() {
		close(b.stop)
		<-b.done
	})
	return b.closeErr
}

func (b *CatFileBatch) loop(p *batchProc) {
	defer func() {
		b.closeErr = p.close()
		close(b.done)
	}()
	for {
		select {
		case <-b.stop:
			return
		case req := <-b.reqs:
			resp := handleCatFileReq(p, req.rev)
			req.reply <- resp
			if resp.err != nil {
				return
			}
		}
	}
}

func handleCatFileReq(p *batchProc, rev string) catFileResp {
	if _, err := io.WriteString(p.stdin, rev+"\n"); err != nil {
		return catFileResp{err: p.wrapErr("git cat-file --batch-check write", err)}
	}
	raw, err := p.stdout.ReadString('\n')
	if err != nil {
		return catFileResp{err: p.wrapErr("git cat-file --batch-check read", err)}
	}
	return parseCatFileCheckLine(strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"), rev)
}

func parseCatFileCheckLine(line, rev string) catFileResp {
	if line == rev+" missing" || strings.HasSuffix(line, " missing") {
		return catFileResp{}
	}
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return catFileResp{err: fmt.Errorf("git cat-file --batch-check: unexpected line %q", line)}
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return catFileResp{err: fmt.Errorf("git cat-file --batch-check: invalid size in %q: %w", line, err)}
	}
	return catFileResp{oid: fields[0], typ: fields[1], size: size, exists: true}
}
