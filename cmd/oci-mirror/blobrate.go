package main

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

var errBlobTooSlow = errors.New("upstream blob download below minimum speed")

const blobRateWindow = time.Minute

type blobRateProgress struct {
	bytes atomic.Int64
	next  io.Writer
}

func (p *blobRateProgress) Write(data []byte) (int, error) {
	p.bytes.Add(int64(len(data)))
	if p.next != nil {
		return p.next.Write(data)
	}
	return len(data), nil
}

func watchBlobRate(ctx context.Context, cancel context.CancelCauseFunc, minRate int64, next io.Writer) io.Writer {
	p := &blobRateProgress{next: next}
	ticker := time.NewTicker(blobRateWindow)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if p.bytes.Swap(0)/int64(blobRateWindow/time.Second) < minRate {
					cancel(errBlobTooSlow)
					return
				}
			}
		}
	}()
	return p
}
