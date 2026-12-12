package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/remote"
)

// maxFetchBytes bounds what fetch downloads.
const maxFetchBytes = 1 << 20

// demoCommands returns the commands the server adds to the shell of the page.
func demoCommands(withFetch bool) []remote.Command {
	commands := []remote.Command{{
		Info: hostcmd.Info{
			Name:        "sha256sum",
			Description: "print the SHA-256 digest of the standard input (runs on the server)",
			Stdin:       true,
		},
		Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
			if len(call.Args) > 0 {
				return hostcmd.Failed("sha256sum: this command only reads its standard input: cat FILE | sha256sum")
			}
			sum := sha256.Sum256(call.Stdin)
			return hostcmd.Result{Stdout: []byte(hex.EncodeToString(sum[:]) + "  -\n")}
		},
	}}
	if withFetch {
		commands = append(commands, fetchCommand(publicOnly))
	}
	return commands
}

// fetchCommand downloads a URL from the server: the sandbox has no network
// of its own. control vets each address the server is about to connect to.
func fetchCommand(control func(network, address string, c syscall.RawConn) error) remote.Command {
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			// No proxy: the check below must see the real destination.
			Proxy:       nil,
			DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: control}).DialContext,
		},
	}
	return remote.Command{
		Info: hostcmd.Info{
			Name:        "fetch",
			Description: "fetch URL: print the content of a public http(s) URL, 1 MiB at most (runs on the server)",
		},
		Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
			if len(call.Args) != 1 {
				return hostcmd.Failed("usage: fetch URL")
			}
			target, err := url.Parse(call.Args[0])
			if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
				return hostcmd.Failed("fetch: the URL must start with http:// or https://")
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
			if err != nil {
				return hostcmd.Failed("fetch: " + err.Error())
			}
			req.Header.Set("User-Agent", "hardness-demo")
			res, err := client.Do(req)
			if err != nil {
				return hostcmd.Failed("fetch: " + err.Error())
			}
			defer func() { _ = res.Body.Close() }()
			body, err := io.ReadAll(io.LimitReader(res.Body, maxFetchBytes+1))
			if err != nil {
				return hostcmd.Failed("fetch: " + err.Error())
			}
			result := hostcmd.Result{Stdout: body}
			if len(body) > maxFetchBytes {
				result.Stdout = body[:maxFetchBytes]
				result.Stderr = fmt.Appendf(result.Stderr, "fetch: the response was cut at %d bytes\n", maxFetchBytes)
				result.ExitCode = 1
			}
			if res.StatusCode >= 400 {
				result.Stderr = fmt.Appendf(result.Stderr, "fetch: HTTP %d\n", res.StatusCode)
				result.ExitCode = 1
			}
			return result
		},
	}
}

var errNotPublic = errors.New("this address is not on the public internet")

// cgnat is the range of carrier-grade NAT, which net.IP.IsPrivate leaves out.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// publicOnly refuses to connect to this machine or to a private network. It
// runs after name resolution, on the address really used, so a public name
// that resolves to a private address is refused too, redirects included.
func publicOnly(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || cgnat.Contains(ip) {
		return errNotPublic
	}
	return nil
}
