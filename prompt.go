package acpx

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	acp "github.com/coder/acp-go-sdk"
)

// PromptBlocks is a prompt's content: the text, then a resource_link for each attached file
// (an absolute path in the agent's file system; a relative one is an error). Every ACP agent
// takes text and resource links (the baseline prompt capabilities): the agent sees the files as
// files, not as words in the text.
func PromptBlocks(text string, files []string) ([]acp.ContentBlock, error) {
	blocks := []acp.ContentBlock{acp.TextBlock(text)}
	for _, f := range files {
		name, uri, err := FileLink(f)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, acp.ResourceLinkBlock(name, uri))
	}
	return blocks, nil
}

// FileLink is the name and file:// URI of an absolute path in the agent's file system, which may
// be another system's than the client's: /…, C:\… and \\host\share\… are taken on each.
func FileLink(file string) (name, uri string, err error) {
	u := url.URL{Scheme: "file"}
	slashed := strings.ReplaceAll(file, `\`, "/")
	switch {
	case strings.HasPrefix(file, "/"):
		u.Path = path.Clean(file)
	case len(file) > 2 && file[1] == ':' && slashed[2] == '/' && (file[0]|0x20 >= 'a' && file[0]|0x20 <= 'z'):
		u.Path = "/" + file[:2] + path.Clean(slashed[2:])
	case strings.HasPrefix(file, `\\`): // \\host\share\…
		host, rest, _ := strings.Cut(slashed[2:], "/")
		if host == "" || host == "?" || host == "." || rest == "" {
			return "", "", fmt.Errorf("acpx: attached file %q: only drive and \\\\host\\share paths are taken", file)
		}
		u.Host, u.Path = host, path.Clean("/"+rest)
	default:
		return "", "", fmt.Errorf("acpx: attached file %q is not an absolute path", file)
	}
	return path.Base(u.Path), u.String(), nil
}

// MaxImage is the largest image ReadImage takes. In base64 it leaves room for the rest of the
// prompt in one message of 10 MiB, more than which the SDKs do not read.
const MaxImage = 5 << 20

// ReadImage reads an image from the client's own file system for a prompt: its base64 data and
// type. Send it only to an agent that takes images (promptCapabilities.image).
func ReadImage(file string) (data, mimeType string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxImage+1))
	if err != nil {
		return "", "", err
	}
	if len(b) > MaxImage {
		return "", "", fmt.Errorf("acpx: image %s is larger than %d bytes", filepath.Base(file), MaxImage)
	}
	mimeType = http.DetectContentType(b)
	if !strings.HasPrefix(mimeType, "image/") {
		return "", "", fmt.Errorf("acpx: %s is not an image (%s)", filepath.Base(file), mimeType)
	}
	return base64.StdEncoding.EncodeToString(b), mimeType, nil
}
