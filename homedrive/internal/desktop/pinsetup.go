package desktop

import (
	"context"
	"fmt"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
)

// pinFSProvider is implemented by a Mount whose VFS the pinner can read
// (rcloneMount). A fake mount that does not implement it gets no pin
// endpoints, which keeps the lifecycle tests free of pinner goroutines.
type pinFSProvider interface {
	PinFS() pins.FS
}

// setupPins builds the pin service for the mount, registers its endpoints on
// srv and starts the pinner. It returns nil when the mount offers no VFS.
// deps.PinsSetup, when set, sees the service before it starts, so the change
// feed (#220) can set its hook and the status endpoint (#221) can keep the
// read API.
func setupPins(srv *control.Server, m Mount, deps Deps, spec Spec) (*pins.Service, error) {
	p, ok := m.(pinFSProvider)
	if !ok {
		return nil, nil
	}
	svc, err := pins.NewService(pins.Options{
		Dir: spec.StateDir, FS: p.PinFS(), CapBytes: spec.CacheMaxSize, Log: deps.Log,
		Probe: probeOf(m),
	})
	if err != nil {
		return nil, fmt.Errorf("pins: %w", err)
	}
	if err := svc.RegisterHandlers(srv); err != nil {
		return nil, fmt.Errorf("pins: %w", err)
	}
	if deps.PinsSetup != nil {
		deps.PinsSetup(svc)
	}
	// The pinner stops with the control server (Done) or with Stop.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-srv.Done(); cancel() }()
	svc.Start(ctx)
	return svc, nil
}

// probeOf returns the cache probe of a mount that has one, or nil.
func probeOf(m Mount) pins.CacheProbe {
	if p, ok := m.(interface{ PinProbe() pins.CacheProbe }); ok {
		return p.PinProbe()
	}
	return nil
}
