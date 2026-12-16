//go:build !linux

package clipboard

import (
	"context"

	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

func CopyText(ctx context.Context, data []byte) error {
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}
	b, err := New(Options{MaxBytes: cfg.MaxPayloadBytes(), SyncImages: true, SyncFiles: true, CacheDir: config.CacheDir()})
	if err != nil {
		return err
	}
	return b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: data})
}
