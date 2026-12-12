package iphone

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"howett.net/plist"
)

// Use the same immutable 27B52 build for the manifest and every component.
const imageRepo = "https://raw.githubusercontent.com/doronz88/DeveloperDiskImage/a9ae4c1c47105d195d860badf04c0e2a835b99d8/PersonalizedImages/Xcode_iOS_DDI_"
const imageBuild = "27B52"

type imageAssets struct {
	identities                          []dict
	image, trustCache, info, volumeHash []byte
}

func downloadImage(ctx context.Context, cryptex bool) (*imageAssets, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var assets imageAssets
	var manifest []byte
	type component struct {
		target *[]byte
		sha256 string
	}
	files := map[string]component{
		"BuildManifest.plist":  {&manifest, "3c4eee2be4a0a853044dc32dbbd62699302b1dfd317aaf4f1cf36368b7639bb0"},
		"Image.dmg":            {&assets.image, "0de55b0ccde9d5790c9c9f4e1a413225443fce7ea75acb503aca11e7d8156646"},
		"Image.dmg.trustcache": {&assets.trustCache, "f0fb56da2829f69b8aae113584349635738e68d77c82a726ed72040890f16bf4"},
	}
	variant := "Personalized"
	if cryptex {
		variant = "Cryptex"
		files = map[string]component{
			"BuildManifest.plist":    {&manifest, "537391eb2f37e604fc693f422c1568af97220067853e663391ba3e8258569d6e"},
			"Image.dmg":              {&assets.image, "500d4139f7963650e6c796d950267ed38909e7d183ad26bba073257529bfe173"},
			"Image.dmg.trustcache":   {&assets.trustCache, "2719aa3f1c99245432512116fb8a56d55ec224c706e545772d4c17c1233ac475"},
			"Image.dmg.cryptex_info": {&assets.info, "0180ee20ce5daa7978fe38f24c742361726789ea6af82c3c1d2afc480734a531"},
			"Image.dmg.root_hash":    {&assets.volumeHash, "5f3281961396be5fe008e11641ffc25c7db24c11d3789ff0c4ff0fa6d47b94ca"},
		}
	}
	cache, _ := os.UserCacheDir()
	for file, part := range files {
		path := ""
		if cache != "" {
			path = filepath.Join(cache, "uclip", "ddi", imageBuild, variant, file)
		}
		data, err := imageComponent(ctx, path, imageRepo+variant+"/"+file, part.sha256)
		if err != nil {
			return nil, err
		}
		*part.target = data
	}
	var build struct {
		BuildIdentities     []dict
		ProductBuildVersion string
	}
	if _, err := plist.Unmarshal(manifest, &build); err != nil || build.ProductBuildVersion != imageBuild {
		return nil, errors.New("invalid Developer Disk Image manifest")
	}
	assets.identities = build.BuildIdentities
	return &assets, nil
}

// Cache only the public image files. A phone with a cached personalization
// ticket can remount the DMG offline. A read-only cache still permits setup.
func imageComponent(ctx context.Context, path, url, digest string) ([]byte, error) {
	const limit = 32 << 20
	valid := func(data []byte) bool { return fmt.Sprintf("%x", sha256.Sum256(data)) == digest }
	if f, err := os.Open(path); err == nil {
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		f.Close()
		if err == nil && valid(data) {
			return data, nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	data, err := fetchImageData(http.DefaultClient, req, limit)
	if err != nil || !valid(data) {
		return nil, errors.New("could not download and verify Developer Disk Image")
	}
	if path != "" && os.MkdirAll(filepath.Dir(path), 0700) == nil {
		if f, err := os.CreateTemp(filepath.Dir(path), ".download-*"); err == nil {
			defer os.Remove(f.Name())
			_, err = f.Write(data)
			if closeErr := f.Close(); err == nil && closeErr == nil {
				os.Rename(f.Name(), path)
			}
		}
	}
	return data, nil
}

func fetchImageData(client *http.Client, req *http.Request, limit int64) ([]byte, error) {
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || res.StatusCode != 200 || len(data) == 0 || int64(len(data)) > limit {
		return nil, errors.New("invalid image response")
	}
	return data, nil
}

// Apple's signing server uses the Apple Root CA, absent from some Linux
// trust stores. Trust it only for this client.
// https://www.apple.com/appleca/AppleIncRootCertificate.cer
//
//go:embed AppleRoot.pem
var appleRoot []byte

func signingClient() *http.Client {
	pool, _ := x509.SystemCertPool()
	if pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(appleRoot)
	return &http.Client{Timeout: time.Minute, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: pool}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func signImage(ctx context.Context, params dict) ([]byte, error) {
	params["@HostPlatformInfo"] = "mac"
	params["@VersionInfo"] = "libauthinstall-1104.0.9"
	params["@UUID"] = strings.ToUpper(uuid.New().String())
	body, err := plist.Marshal(params, plist.XMLFormat)
	if err != nil {
		return nil, errors.New("invalid image signing request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://gs.apple.com/TSS/controller?action=2", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("User-Agent", "InetURL/1.0")
	reply, err := fetchImageData(signingClient(), req, 2<<20)
	if err != nil {
		return nil, errors.New("could not contact Apple's signing server")
	}
	status, payload, ok := bytes.Cut(reply, []byte("REQUEST_STRING="))
	var response dict
	if ok && bytes.Contains(status, []byte("MESSAGE=SUCCESS")) {
		if _, err := plist.Unmarshal(payload, &response); err == nil {
			for _, key := range []string{"Cryptex1,Ticket", "ApImg4Ticket"} {
				if ticket, _ := response[key].([]byte); len(ticket) > 0 {
					return ticket, nil
				}
			}
		}
	}
	return nil, errors.New("Apple did not sign the Developer Disk Image")
}
