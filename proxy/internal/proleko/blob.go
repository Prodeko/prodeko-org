package proleko

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Azure Blob Storage, where the old site kept the magazine and where it is
// kept now: the PDFs appear at static.prodeko.org next to the old issues.
//
// The proxy signs in with the VM's managed identity, from the instance
// metadata service, so no storage key is configured anywhere. The identity
// needs the Storage Blob Data Contributor role on the container.
//
// Only the REST calls needed are implemented, rather than pulling in the
// Azure SDK: Put Block and Put Block List for the PDF, which is streamed in
// blocks and never held whole in memory, and Put Blob for the cover.

const (
	// blockSize is how much of a PDF is held in memory and sent per request.
	// 200 MB in 8 MB blocks is 25 requests, far below the 50 000 a blob may
	// have.
	blockSize = 8 << 20

	storageVersion = "2023-11-03"

	// The instance metadata service. Reachable from a container on a Docker
	// bridge network, because the VM routes it.
	imdsTokenURL    = "http://169.254.169.254/metadata/identity/oauth2/token"
	storageResource = "https://storage.azure.com/"
)

type blobStore struct {
	base   string // PROLEKO_BLOB_URL, ending in a slash
	client *http.Client
	token  *tokenSource
}

// NewBlob returns a handler that writes to Azure Blob Storage. blobURL is the
// folder the files are written to. The handler answers with paths below it,
// "<year>/proleko-…pdf", exactly as with a directory; the site puts its
// public address (params.prolekoMedia) in front.
//
// Nothing is checked against Azure here: a missing role or an unreachable
// metadata service shows up on the first upload, in the log and as an error
// to the editor, instead of keeping the editor login from starting.
func NewBlob(blobURL string, log *slog.Logger) (*Handler, error) {
	if !strings.HasPrefix(blobURL, "https://") || !strings.HasSuffix(blobURL, "/") {
		return nil, fmt.Errorf("proleko: %q must be an https URL ending in a slash", blobURL)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	h := newHandler(log)
	h.blob = &blobStore{
		base:   blobURL,
		client: client,
		token:  &tokenSource{url: imdsTokenURL, client: &http.Client{Timeout: 10 * time.Second}},
	}
	return h, nil
}

// stagePDF streams a PDF into uncommitted blocks of the blob name. Nothing
// is visible until commit; blocks that are never committed are dropped by
// Azure after a week. It enforces the size limit and the %PDF- signature.
func (b *blobStore) stagePDF(ctx context.Context, name string, r io.Reader) ([]string, error) {
	var (
		ids   []string
		total int64
		buf   = make([]byte, blockSize)
	)
	r = io.LimitReader(r, MaxPDFBytes+1)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if total == 0 && !bytes.HasPrefix(buf[:n], []byte("%PDF-")) {
				return nil, refuse(http.StatusBadRequest, "Tiedosto ei ole PDF.")
			}
			total += int64(n)
			if total > MaxPDFBytes {
				return nil, refuse(http.StatusRequestEntityTooLarge, "PDF saa olla enintään %d Mt.", MaxPDFBytes>>20)
			}
			// Every ID of one blob must have the same length before encoding.
			id := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("block-%06d", len(ids))))
			if err := b.do(ctx, http.MethodPut, name, url.Values{"comp": {"block"}, "blockid": {id}},
				nil, buf[:n]); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if total == 0 {
		return nil, refuse(http.StatusBadRequest, "Tiedosto ei ole PDF.")
	}
	return ids, nil
}

// commitPDF makes the staged blocks the blob's content.
func (b *blobStore) commitPDF(ctx context.Context, name string, ids []string) error {
	type list struct {
		XMLName xml.Name `xml:"BlockList"`
		Latest  []string `xml:"Latest"`
	}
	body, err := xml.Marshal(list{Latest: ids})
	if err != nil {
		return err
	}
	return b.do(ctx, http.MethodPut, name, url.Values{"comp": {"blocklist"}},
		http.Header{"X-Ms-Blob-Content-Type": {"application/pdf"}},
		append([]byte(xml.Header), body...))
}

// putCover writes the cover JPEG in one request.
func (b *blobStore) putCover(ctx context.Context, name string, data []byte) error {
	return b.do(ctx, http.MethodPut, name, nil, http.Header{
		"X-Ms-Blob-Type": {"BlockBlob"},
		"Content-Type":   {"image/jpeg"},
	}, data)
}

func (b *blobStore) do(ctx context.Context, method, name string, query url.Values, header http.Header, body []byte) error {
	tok, err := b.token.get(ctx)
	if err != nil {
		return fmt.Errorf("managed identity token: %w", err)
	}
	u := b.base + name
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Ms-Version", storageVersion)
	req.Header.Set("X-Ms-Date", time.Now().UTC().Format(http.TimeFormat))
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("%s %s: %s: %s", method, name, resp.Status, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// tokenSource fetches and caches the managed identity's storage token.
type tokenSource struct {
	url    string
	client *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (t *tokenSource) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.expires) > 5*time.Minute {
		return t.token, nil
	}
	q := url.Values{"api-version": {"2018-02-01"}, "resource": {storageResource}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata", "true")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresOn   string `json:"expires_on"` // Unix seconds, as a string
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.AccessToken == "" {
		return "", errors.New("no access_token in the response")
	}
	secs, err := strconv.ParseInt(body.ExpiresOn, 10, 64)
	if err != nil {
		secs = time.Now().Add(time.Hour).Unix()
	}
	t.token, t.expires = body.AccessToken, time.Unix(secs, 0)
	return t.token, nil
}

// storeBlob is store for Azure: the same form, in the same order, but the PDF
// is streamed into blocks as it arrives instead of into a temporary file.
// The cover is written before the PDF is committed, so a visible PDF always
// has its cover.
func (h *Handler) storeBlob(r *http.Request) (result, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return result{}, refuse(http.StatusBadRequest, "Lomake puuttuu tai on väärää muotoa.")
	}
	ctx := r.Context()

	var (
		year, number int
		base         string
		blocks       []string
		cover        []byte
	)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return result{}, err
		}
		switch part.FormName() {
		case "year", "number":
			b, err := io.ReadAll(io.LimitReader(part, maxFieldBytes))
			if err != nil {
				return result{}, err
			}
			n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			if part.FormName() == "year" {
				year = n
			} else {
				number = n
			}
		case "pdf":
			if base != "" {
				return result{}, refuse(http.StatusBadRequest, "Lähetä yksi PDF kerrallaan.")
			}
			if err := h.checkIssue(year, number); err != nil {
				return result{}, err
			}
			if base, err = fileBase(year, number); err != nil {
				return result{}, err
			}
			if blocks, err = h.blob.stagePDF(ctx, base+".pdf", part); err != nil {
				return result{}, err
			}
		case "cover":
			if cover != nil {
				return result{}, refuse(http.StatusBadRequest, "Lähetä yksi kansikuva kerrallaan.")
			}
			if cover, err = readCover(part); err != nil {
				return result{}, err
			}
		default:
			return result{}, refuse(http.StatusBadRequest, "Tuntematon kenttä %q.", part.FormName())
		}
		part.Close()
	}
	if base == "" {
		return result{}, refuse(http.StatusBadRequest, "PDF puuttuu.")
	}

	res := result{PDF: base + ".pdf"}
	if cover != nil {
		if err := h.blob.putCover(ctx, base+".jpg", cover); err != nil {
			return result{}, err
		}
		res.Cover = base + ".jpg"
	}
	if err := h.blob.commitPDF(ctx, base+".pdf", blocks); err != nil {
		return result{}, err
	}
	return res, nil
}
