package android

// When another application owns USB or Android Wireless debugging, use
// its adb server's smart socket. Never start, stop or reconfigure a server.
import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

type sharedServer struct{ network, address string }

func serverEndpoint() (sharedServer, error) {
	host := os.Getenv("ANDROID_ADB_SERVER_ADDRESS")
	if host == "" {
		host = "127.0.0.1"
	}
	port := os.Getenv("ANDROID_ADB_SERVER_PORT")
	if port == "" {
		port = "5037"
	}
	if sock := os.Getenv("ADB_SERVER_SOCKET"); sock != "" {
		kind, path, _ := strings.Cut(sock, ":")
		switch kind {
		case "local", "localfilesystem":
			return sharedServer{"unix", path}, nil
		case "localabstract":
			return sharedServer{"unix", "@" + path}, nil
		case "tcp":
			if strings.Contains(path, ":") {
				return sharedServer{"tcp", path}, nil
			}
			host, port = "127.0.0.1", path
		default:
			return sharedServer{}, errors.New("unsupported ADB_SERVER_SOCKET")
		}
	}
	return sharedServer{"tcp", net.JoinHostPort(host, port)}, nil
}

func (s sharedServer) dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, s.network, s.address)
}

func request(c net.Conn, cmd string) error {
	if len(cmd) > 65535 {
		return errors.New("adb request too large")
	}
	if _, err := fmt.Fprintf(c, "%04x%s", len(cmd), cmd); err != nil {
		return err
	}
	var reply [4]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return err
	}
	if string(reply[:]) != "OKAY" {
		return errors.New("adb server refused request")
	}
	return nil
}

func (s sharedServer) query(ctx context.Context, cmd string) ([]byte, error) {
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if err := request(c, cmd); err != nil {
		return nil, err
	}
	var size [4]byte
	if _, err := io.ReadFull(c, size[:]); err != nil {
		return nil, err
	}
	n, err := strconv.ParseUint(string(size[:]), 16, 16)
	if err != nil {
		return nil, err
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(c, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (s sharedServer) devices(ctx context.Context) ([]device, error) {
	data, err := s.query(ctx, "host:devices")
	if err != nil {
		return nil, err
	}
	var list []device
	for _, line := range strings.Split(string(data), "\n") {
		id, state, ok := strings.Cut(line, "\t")
		if !ok || id == "" {
			continue
		}
		if strings.HasPrefix(state, "no permissions") {
			state = "no permissions"
		}
		list = append(list, device{transport: id, state: state, shared: &s})
	}
	return list, nil
}

type sharedPhone struct {
	server sharedServer
	id     string
}

func (p sharedPhone) Close() error { return nil }

func (p sharedPhone) open(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	c, err := p.server.dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	for _, cmd := range []string{"host:transport:" + p.id, service} {
		if err := request(c, cmd); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}
