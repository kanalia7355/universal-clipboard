package main

import (
	"context"
	"log"
	"sync"

	"github.com/narasaka/universal-clipboard/internal/config"
)

// macOS gets iPhone copies through Universal Clipboard.
func startIPhone(context.Context, *config.Config, *log.Logger, *sync.WaitGroup) {}

func startAndroid(context.Context, *config.Config, *log.Logger, *sync.WaitGroup) {}

func warnSharedPairing() {}
