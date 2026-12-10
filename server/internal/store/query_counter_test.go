package store

import "context"

// queryCounter 는 읽는 면 하나의 질의 수를 센다(비용이 입력 크기에 비례하지 않는지 재는 자리).
type queryCounter struct {
	Reader
	n int
}

func (c *queryCounter) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	c.n++
	return c.Reader.QueryContext(ctx, q, args...)
}

func (c *queryCounter) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	c.n++
	return c.Reader.QueryRowContext(ctx, q, args...)
}
