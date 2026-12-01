// Package launchguard carries a caller's lease check to a sandbox or
// worktree adapter's actual launch boundary without changing the ports.
package launchguard

import "context"

type key struct{}

func WithCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, key{}, check)
}

func Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if check, ok := ctx.Value(key{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return nil
}
