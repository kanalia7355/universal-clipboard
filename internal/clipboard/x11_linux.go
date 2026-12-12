package clipboard

// X11 selections are owned by a window and served on demand. Use ICCCM
// INCR on both sides so large copies stay within the X server request size.

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type xSelection struct {
	*xgb.Conn
	raw                      net.Conn
	win                      x.Window
	clipboard, targets, incr x.Atom
	chunk                    int
}

func (s *xSelection) atom(name string) (x.Atom, error) {
	r, err := x.InternAtom(s.Conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	return r.Atom, nil
}

func (s *xSelection) abort() { s.raw.Close() }

func openSelection(ctx context.Context) (*xSelection, error) {
	raw, c, err := dialX11(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	setup := x.Setup(c)
	s := &xSelection{Conn: c, raw: raw, chunk: min(64<<10, int(setup.MaximumRequestLength)*4-24)}
	s.win, err = x.NewWindowId(c)
	if err == nil {
		err = x.CreateWindowChecked(c, 0, s.win, setup.DefaultScreen(c).Root, 0, 0, 1, 1, 0, x.WindowClassInputOnly, 0, x.CwEventMask, []uint32{x.EventMaskPropertyChange}).Check()
	}
	if err == nil {
		s.clipboard, err = s.atom("CLIPBOARD")
	}
	if err == nil {
		s.targets, err = s.atom("TARGETS")
	}
	if err == nil {
		s.incr, err = s.atom("INCR")
	}
	if err != nil {
		raw.Close()
		return nil, err
	}
	return s, nil
}

func (s *xSelection) wait(match func(xgb.Event) bool) error {
	for {
		e, err := s.WaitForEvent()
		if err != nil {
			return err
		}
		if e == nil {
			return io.ErrClosedPipe
		}
		if match(e) {
			return nil
		}
	}
}

func (s *xSelection) receive(target x.Atom, limit int) ([]byte, error) {
	// Use a private requestor window. Discard notifications caused by the
	// initial property write until the owner sends SelectionNotify.
	// An abandoned INCR stream must not overwrite a fallback format.
	prop := target
	x.ConvertSelection(s.Conn, s.win, s.clipboard, target, prop, x.TimeCurrentTime)
	err := s.wait(func(e xgb.Event) bool {
		ev, ok := e.(x.SelectionNotifyEvent)
		if ok && ev.Requestor == s.win && ev.Selection == s.clipboard && ev.Target == target {
			prop = ev.Property
			return true
		}
		return false
	})
	if err != nil || prop == x.AtomNone {
		return nil, err
	}
	return s.readProperty(prop, limit)
}

func (s *xSelection) readProperty(prop x.Atom, limit int) ([]byte, error) {
	var out []byte
	for incremental := false; ; incremental = true {
		// Deleting the property acknowledges each part and requests the next.
		r, err := x.GetProperty(s.Conn, true, s.win, prop, x.AtomAny, 0, uint32((limit-len(out)+3)/4)+1).Reply()
		if err != nil {
			return nil, err
		}
		if r.BytesAfter != 0 || len(out)+len(r.Value) > limit {
			return nil, errSelectionTooLarge
		}
		if !incremental && r.Type == s.incr {
			if r.Format != 32 || len(r.Value) != 4 {
				return nil, errors.New("invalid X11 INCR header")
			}
			if uint64(xgb.Get32(r.Value)) > uint64(limit) {
				return nil, errSelectionTooLarge
			}
		} else {
			if r.Type == s.incr || r.Type == x.AtomNone {
				return nil, errors.New("invalid X11 selection data")
			}
			if !incremental {
				return r.Value, nil
			}
			if len(r.Value) == 0 {
				return out, nil
			}
			out = append(out, r.Value...)
		}
		if err := s.wait(func(e xgb.Event) bool {
			ev, ok := e.(x.PropertyNotifyEvent)
			return ok && ev.Window == s.win && ev.Atom == prop && ev.State == x.PropertyNewValue
		}); err != nil {
			return nil, err
		}
	}
}

func (b *linuxBackend) readX11(ctx context.Context) (*protocol.ClipboardItem, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s, err := openSelection(ctx)
	if err != nil {
		return nil, false, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.abort)
	defer stop()
	owner, err := x.GetSelectionOwner(s.Conn, s.clipboard).Reply()
	if err != nil || owner.Owner == 0 {
		return nil, false, err
	}
	raw, err := s.receive(s.targets, 4096)
	if err != nil {
		return nil, false, err
	}
	offered := make(map[string]x.Atom)
	for len(raw) >= 4 {
		id := x.Atom(xgb.Get32(raw))
		raw = raw[4:]
		atom, err := x.GetAtomName(s.Conn, id).Reply()
		if err != nil {
			return nil, false, err
		}
		name := strings.ToLower(atom.Name)
		if sensitiveFormat(name) {
			return nil, false, nil
		}
		offered[name] = id
	}
	var oversized bool
	item, err := b.selected(func(mime string, limit int) ([]byte, error) {
		id, ok := offered[mime]
		if !ok {
			return nil, nil
		}
		current, err := x.GetSelectionOwner(s.Conn, s.clipboard).Reply()
		if err != nil || current.Owner != owner.Owner {
			return nil, err
		}
		data, err := s.receive(id, limit)
		if errors.Is(err, errSelectionTooLarge) {
			oversized = true
		}
		return data, err
	})
	return item, oversized, err
}

type xOwner struct {
	mu     sync.Mutex
	active *xSelection
}

func (o *xOwner) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.active != nil {
		o.active.abort()
		o.active = nil
	}
}

func (o *xOwner) publish(ctx context.Context, mimes []string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s, err := openSelection(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, s.abort)
	defer stop()
	formats := make(map[x.Atom]xPayload)
	var utf8 x.Atom
	for _, name := range mimes {
		atom, err := s.atom(name)
		if err != nil {
			s.Close()
			return err
		}
		payload := xPayload{atom, data}
		switch name {
		case "UTF8_STRING":
			utf8 = atom
		case "TEXT":
			payload.typ = utf8
		case "STRING":
			payload.data = latin1(data)
			if payload.data == nil {
				continue
			}
		}
		formats[atom] = payload
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := x.SetSelectionOwnerChecked(s.Conn, s.win, s.clipboard, x.TimeCurrentTime).Check(); err != nil {
		s.Close()
		return err
	}
	if !stop() {
		return ctx.Err()
	}
	o.active = s
	go func() {
		s.serve(formats)
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.active == s {
			o.active = nil
		}
		s.Close()
	}()
	return nil
}

type xPayload struct {
	typ  x.Atom
	data []byte
}

// X11 STRING is ISO-8859-1. Omit it if the text needs Unicode.
func latin1(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for _, r := range string(data) {
		if r > 255 {
			return nil
		}
		out = append(out, byte(r))
	}
	return out
}

func (s *xSelection) serve(formats map[x.Atom]xPayload) {
	type key struct {
		win  x.Window
		prop x.Atom
	}
	type transfer struct {
		target x.Atom
		offset int
	}
	pending := make(map[key]transfer)
	targets := make([]byte, 4*(len(formats)+1))
	xgb.Put32(targets, uint32(s.targets))
	i := 4
	for id := range formats {
		xgb.Put32(targets[i:], uint32(id))
		i += 4
	}
	var expiry *time.Timer
	for expiry == nil || len(pending) > 0 {
		event, err := s.WaitForEvent()
		if err != nil {
			continue // the requestor may have exited mid-transfer
		}
		switch ev := event.(type) {
		case nil:
			return
		case x.SelectionClearEvent:
			// Finish INCR pastes that started while we owned the selection.
			// A stalled requestor must not retain an old clipboard indefinitely.
			if len(pending) == 0 {
				return
			}
			if expiry == nil {
				expiry = time.AfterFunc(3*time.Second, s.abort)
				defer expiry.Stop()
			}
		case x.SelectionRequestEvent:
			payload, offered := formats[ev.Target]
			data := payload.data
			prop := ev.Property
			if prop == x.AtomNone {
				prop = ev.Target
			}
			switch {
			case expiry != nil:
				prop = x.AtomNone // Refuse requests that raced the ownership change.
			case ev.Target == s.targets:
				x.ChangeProperty(s.Conn, x.PropModeReplace, ev.Requestor, prop, x.AtomAtom, 32, uint32(len(targets)/4), targets)
			case !offered:
				prop = x.AtomNone
			case len(data) <= s.chunk:
				x.ChangeProperty(s.Conn, x.PropModeReplace, ev.Requestor, prop, payload.typ, 8, uint32(len(data)), data)
			default:
				// The requestor deletes INCR and each subsequent part when ready.
				x.ChangeWindowAttributes(s.Conn, ev.Requestor, x.CwEventMask, []uint32{x.EventMaskPropertyChange | x.EventMaskStructureNotify})
				var size [4]byte
				xgb.Put32(size[:], uint32(len(data)))
				pending[key{ev.Requestor, prop}] = transfer{target: ev.Target}
				x.ChangeProperty(s.Conn, x.PropModeReplace, ev.Requestor, prop, s.incr, 32, 1, size[:])
			}
			reply := x.SelectionNotifyEvent{Time: ev.Time, Requestor: ev.Requestor, Selection: ev.Selection, Target: ev.Target, Property: prop}
			x.SendEvent(s.Conn, false, ev.Requestor, 0, string(reply.Bytes()))
		case x.PropertyNotifyEvent:
			k := key{ev.Window, ev.Atom}
			part, ok := pending[k]
			if !ok || ev.State != x.PropertyDelete {
				continue
			}
			if expiry != nil {
				expiry.Reset(3 * time.Second)
			}
			payload := formats[part.target]
			data := payload.data
			chunk := data[part.offset:min(len(data), part.offset+s.chunk)]
			x.ChangeProperty(s.Conn, x.PropModeReplace, k.win, k.prop, payload.typ, 8, uint32(len(chunk)), chunk)
			if len(chunk) == 0 {
				delete(pending, k)
			} else {
				part.offset += len(chunk)
				pending[k] = part
			}
		case x.DestroyNotifyEvent:
			for k := range pending {
				if k.win == ev.Window {
					delete(pending, k)
				}
			}
		}
	}
}
