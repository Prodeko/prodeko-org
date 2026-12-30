package proleko

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
)

// Azure Blob Storage, where the old site kept the magazine and where it is
// kept now: the PDFs appear at static.prodeko.org next to the old issues.
//
// The proxy signs its requests with the storage account's shared key when it
// is given one, and otherwise signs in with the host's managed identity, which
// needs Storage Blob Data Contributor on the container. The Azure SDK does the
// uploading, streaming the PDF in blocks so a 200 MB issue is never held in
// memory whole.

// uploader is where storeBlob writes: Azure in production, a map in tests.
type uploader interface {
	upload(ctx context.Context, name, contentType string, r io.Reader) error
}

type azureBlob struct {
	container *container.Client
	prefix    string // the folder inside the container, ending in a slash
}

func (a *azureBlob) upload(ctx context.Context, name, contentType string, r io.Reader) error {
	_, err := a.container.NewBlockBlobClient(a.prefix+name).UploadStream(ctx, r, &blockblob.UploadStreamOptions{
		BlockSize:   8 << 20,
		Concurrency: 1,
		HTTPHeaders: &blob.HTTPHeaders{BlobContentType: &contentType},
	})
	return err
}

// NewBlob returns a handler that writes to the Azure Blob Storage folder
// blobURL, https://<account>.blob.core.windows.net/<container>/<folder>/. It
// answers with paths below that folder, "<year>/proleko-…pdf", exactly as
// with a directory; the site puts its public address (params.prolekoMedia)
// in front.
//
// key is the account's shared key, or empty to use the managed identity.
//
// Nothing is checked against Azure here: a missing role or a wrong key shows
// up on the first upload, in the log and as an error to the editor, instead of
// keeping the editor login from starting.
func NewBlob(blobURL, key string, log *slog.Logger) (*Handler, error) {
	b, err := newAzureBlob(blobURL, key, nil)
	if err != nil {
		return nil, err
	}
	h := newHandler(log)
	h.blob = b
	return h, nil
}

func newAzureBlob(blobURL, key string, opts *container.ClientOptions) (*azureBlob, error) {
	u, err := url.Parse(blobURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || !strings.HasSuffix(u.Path, "/") {
		return nil, fmt.Errorf("proleko: %q must be an https URL of a folder, ending in a slash", blobURL)
	}
	name, prefix, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if name == "" {
		return nil, fmt.Errorf("proleko: %q names no container", blobURL)
	}
	client, err := newContainerClient(u, name, key, opts)
	if err != nil {
		return nil, fmt.Errorf("proleko: %w", err)
	}
	return &azureBlob{container: client, prefix: prefix}, nil
}

func newContainerClient(u *url.URL, name, key string, opts *container.ClientOptions) (*container.Client, error) {
	containerURL := u.Scheme + "://" + u.Host + "/" + name
	if key != "" {
		account, _, _ := strings.Cut(u.Host, ".")
		cred, err := container.NewSharedKeyCredential(account, key)
		if err != nil {
			return nil, fmt.Errorf("shared key: %w", err)
		}
		return container.NewClientWithSharedKeyCredential(containerURL, cred, opts)
	}
	cred, err := azidentity.NewManagedIdentityCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("managed identity: %w", err)
	}
	return container.NewClient(containerURL, cred, opts)
}

// checkedPDF passes a PDF through to the upload, refusing it if it does not
// start with %PDF- or grows past MaxPDFBytes. The refusal is kept in err,
// because the SDK may wrap what a reader returns.
type checkedPDF struct {
	r   io.Reader
	n   int64
	err error
}

func newCheckedPDF(r io.Reader) (*checkedPDF, error) {
	head := make([]byte, 5)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	if !bytes.Equal(head[:n], []byte("%PDF-")) {
		return nil, refuse(http.StatusBadRequest, "Tiedosto ei ole PDF.")
	}
	return &checkedPDF{r: io.MultiReader(bytes.NewReader(head), r)}, nil
}

func (c *checkedPDF) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > MaxPDFBytes {
		c.err = refuse(http.StatusRequestEntityTooLarge, "PDF saa olla enintään %d Mt.", MaxPDFBytes>>20)
		return 0, c.err
	}
	return n, err
}

// storeBlob is store for Azure: the same form, in the same order, but the PDF
// is streamed to Azure as it arrives instead of into a temporary file.
func (h *Handler) storeBlob(r *http.Request) (result, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return result{}, refuse(http.StatusBadRequest, "Lomake puuttuu tai on väärää muotoa.")
	}
	ctx := r.Context()

	var (
		year, number int
		base         string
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
			pdf, err := newCheckedPDF(part)
			if err != nil {
				return result{}, err
			}
			if base, err = fileBase(year, number); err != nil {
				return result{}, err
			}
			if err := h.blob.upload(ctx, base+".pdf", "application/pdf", pdf); err != nil {
				if pdf.err != nil {
					return result{}, pdf.err
				}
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
		if err := h.blob.upload(ctx, base+".jpg", "image/jpeg", bytes.NewReader(cover)); err != nil {
			return result{}, err
		}
		res.Cover = base + ".jpg"
	}
	return res, nil
}
