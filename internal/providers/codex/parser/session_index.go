package parser

import (
	"context"
	"os"
	"time"

	"goodkind.io/clyde/internal/conversation"
	codexstore "goodkind.io/clyde/internal/providers/codex/store"
)

// sessionIndexStamp is the file state of one session index file. An unknown
// stamp never permits reuse.
type sessionIndexStamp struct {
	path  string
	file  conversation.FileStamp
	known bool
}

func unknownSessionIndexStamp() sessionIndexStamp {
	return sessionIndexStamp{
		path:  "",
		file:  conversation.FileStamp{Size: 0, Mtime: time.Time{}},
		known: false,
	}
}

func (stamp sessionIndexStamp) permitsReuse(current sessionIndexStamp) bool {
	return stamp.known && current.known && stamp.path == current.path &&
		stamp.file.Equal(current.file)
}

// loadSessionIndex returns the session index of the last Discover while the
// file is unchanged and reads the file otherwise. The stamp precedes the read.
// A write during the read then gives the next Discover a different stamp.
func (p *Parser) loadSessionIndex(
	ctx context.Context,
	path string,
) (codexstore.SessionIndex, sessionIndexStamp, error) {
	stamp := unknownSessionIndexStamp()
	if info, err := os.Stat(path); err == nil {
		stamp.path = path
		stamp.file = conversation.FileStamp{Size: info.Size(), Mtime: info.ModTime()}
		stamp.known = true
	}

	p.mu.Lock()
	prior := p.index
	priorStamp := p.indexStamp
	p.mu.Unlock()

	if priorStamp.permitsReuse(stamp) {
		return prior, stamp, nil
	}

	index, err := p.readIndex(ctx, path)

	return index, stamp, err
}
