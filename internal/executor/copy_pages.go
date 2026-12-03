package executor

import (
	"context"
	"errors"
	"io"

	"github.com/hashicorp/go-multierror"
	"github.com/samuelncui/acp"
)

// RunCopyPages feeds bounded caller-owned pages and always drains accepted ACP work. Each page
// takes its place in read order in failures before ACP sees it, which is the order the I/O failure
// limit counts in. Callers own item policy and must drain their result writer after this returns.
func RunCopyPages(ctx context.Context, engine *acp.StreamCopyer, failures *ReadFailures, next func(context.Context) ([]acp.Item, error)) (rerr error) {
	// Drain accepted work without losing an independent page or Submit failure to the pipeline's final error.
	defer func() {
		err := engine.Close()
		if err == nil || errors.Is(rerr, err) {
			return
		}
		if rerr == nil {
			rerr = err
			return
		}
		rerr = multierror.Append(rerr, err).ErrorOrNil()
	}()

	// A failed page is never submitted; accepted earlier items still settle through the deferred drain.
	for {
		items, err := next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		failures.Issue(items)
		if err := engine.Submit(items...); err != nil {
			return err
		}
	}
}
