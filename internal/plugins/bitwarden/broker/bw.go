package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BW is the slice of the Bitwarden CLI the broker uses. The real one is
// cliBW; tests use a fake. Values returned here stay inside the broker.
type BW interface {
	Status(ctx context.Context) (BWStatus, error)
	ConfigServer(ctx context.Context, server string) error
	LoginAPIKey(ctx context.Context, clientID, clientSecret string) error
	Unlock(ctx context.Context, password string) (session string, err error)
	Lock(ctx context.Context) error
	Sync(ctx context.Context, session string) error
	ListFolders(ctx context.Context, session string) ([]Folder, error)
	ListItems(ctx context.Context, session, folderID string) ([]Item, error)
	TOTP(ctx context.Context, session, id string) (string, error)
	Generate(ctx context.Context, length int) (string, error)
	CreateItem(ctx context.Context, session string, item Item) (Item, error)
}

// BWStatus is `bw status`, without the account email.
type BWStatus struct {
	ServerURL string `json:"serverUrl"`
	Status    string `json:"status"`
	LastSync  string `json:"lastSync"`
}

// Folder is a vault folder.
type Folder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Item is a vault item as `bw` prints it. It holds values: it never leaves
// the broker; meta() is what does.
type Item struct {
	ID           string  `json:"id,omitempty"`
	Type         int     `json:"type"`
	Name         string  `json:"name"`
	FolderID     string  `json:"folderId,omitempty"`
	Notes        string  `json:"notes,omitempty"`
	Login        *Login  `json:"login,omitempty"`
	Fields       []Field `json:"fields,omitempty"`
	RevisionDate string  `json:"revisionDate,omitempty"` // RFC 3339; string so a new item sends none
}

// Login is the login part of an item.
type Login struct {
	Username string     `json:"username,omitempty"`
	Password string     `json:"password,omitempty"`
	TOTP     string     `json:"totp,omitempty"`
	URIs     []LoginURI `json:"uris,omitempty"`
}

// LoginURI is one URI of a login.
type LoginURI struct {
	URI   string `json:"uri"`
	Match *int   `json:"match"`
}

// Field is a custom field.
type Field struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Type  int    `json:"type"`
}

// bwTimeout bounds every bw call.
var bwTimeout = 60 * time.Second

// cliBW runs the `bw` CLI with its own state directory, so it can never
// share state with the node's system vault.
type cliBW struct {
	mu      sync.Mutex // one bw process at a time: bw rewrites data.json non-atomically
	bin     string
	appData string
	caFile  string
}

// NewCLI returns the real BW backed by the bw binary.
func NewCLI(c *Config) BW {
	bin := c.BWPath
	if bin == "" {
		bin = "bw"
	}
	return &cliBW{bin: bin, appData: c.AppDataDir, caFile: c.CAFile}
}

// run executes bw. Secrets go in extraEnv or stdin, never in argv (argv is
// visible to every local user through ps). bw's stderr is never put in an
// error: it can quote its input, so failures carry the command and exit code
// only.
func (b *cliBW) run(ctx context.Context, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, bwTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.bin, args...)
	env := []string{
		"BITWARDENCLI_APPDATA_DIR=" + b.appData,
		"BW_NOINTERACTION=true",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "NODE_EXTRA_CA_CERTS"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if b.caFile != "" {
		env = append(env, "NODE_EXTRA_CA_CERTS="+b.caFile)
	}
	cmd.Env = append(env, extraEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, io.Discard
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("bw %s failed (exit %d)", args[0], ee.ExitCode())
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("bw %s timed out", args[0])
		}
		return nil, fmt.Errorf("bw %s could not run", args[0])
	}
	return stdout.Bytes(), nil
}

func sessEnv(session string) []string { return []string{"BW_SESSION=" + session} }

func (b *cliBW) Status(ctx context.Context) (BWStatus, error) {
	out, err := b.run(ctx, nil, nil, "status")
	if err != nil {
		return BWStatus{}, err
	}
	var s BWStatus
	if err := json.Unmarshal(lastJSON(out), &s); err != nil {
		return BWStatus{}, fmt.Errorf("bw status: %w", err)
	}
	return s, nil
}

func (b *cliBW) ConfigServer(ctx context.Context, server string) error {
	_, err := b.run(ctx, nil, nil, "config", "server", server)
	return err
}

func (b *cliBW) LoginAPIKey(ctx context.Context, id, secret string) error {
	_, err := b.run(ctx, []string{"BW_CLIENTID=" + id, "BW_CLIENTSECRET=" + secret}, nil, "login", "--apikey")
	return err
}

func (b *cliBW) Unlock(ctx context.Context, password string) (string, error) {
	out, err := b.run(ctx, []string{"COGVAULTD_PW=" + password}, nil, "unlock", "--passwordenv", "COGVAULTD_PW", "--raw")
	if err != nil {
		return "", errors.New("unlock failed (wrong password, or the server refused)")
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", errors.New("unlock returned no session")
	}
	return s, nil
}

func (b *cliBW) Lock(ctx context.Context) error {
	_, err := b.run(ctx, nil, nil, "lock")
	return err
}

func (b *cliBW) Sync(ctx context.Context, session string) error {
	_, err := b.run(ctx, sessEnv(session), nil, "sync")
	return err
}

func (b *cliBW) ListFolders(ctx context.Context, session string) ([]Folder, error) {
	out, err := b.run(ctx, sessEnv(session), nil, "list", "folders")
	if err != nil {
		return nil, err
	}
	var f []Folder
	if err := json.Unmarshal(lastJSON(out), &f); err != nil {
		return nil, fmt.Errorf("bw list folders: %w", err)
	}
	return f, nil
}

func (b *cliBW) ListItems(ctx context.Context, session, folderID string) ([]Item, error) {
	out, err := b.run(ctx, sessEnv(session), nil, "list", "items", "--folderid", folderID)
	if err != nil {
		return nil, err
	}
	var items []Item
	if err := json.Unmarshal(lastJSON(out), &items); err != nil {
		return nil, errors.New("bw list items: unparseable output")
	}
	return items, nil
}

func (b *cliBW) TOTP(ctx context.Context, session, id string) (string, error) {
	out, err := b.run(ctx, sessEnv(session), nil, "get", "totp", id)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (b *cliBW) Generate(ctx context.Context, length int) (string, error) {
	out, err := b.run(ctx, nil, nil, "generate", "-ulns", "--length", strconv.Itoa(length))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CreateItem sends the item as base64 JSON on stdin (bw create reads the
// encoded item from stdin when no argument is given), so the new password
// never appears in argv.
func (b *cliBW) CreateItem(ctx context.Context, session string, it Item) (Item, error) {
	raw, err := json.Marshal(it)
	if err != nil {
		return Item{}, err
	}
	enc := []byte(base64.StdEncoding.EncodeToString(raw))
	out, err := b.run(ctx, sessEnv(session), enc, "create", "item")
	if err != nil {
		return Item{}, err
	}
	var created Item
	if err := json.Unmarshal(lastJSON(out), &created); err != nil {
		return Item{}, errors.New("bw create item: unparseable output")
	}
	return created, nil
}

// lastJSON skips any warning lines bw prints before its JSON: it returns the
// first line (and the rest) that starts a valid JSON document.
func lastJSON(b []byte) []byte {
	for off := 0; off < len(b); {
		rest := bytes.TrimLeft(b[off:], " \t\r\n")
		if len(rest) > 0 && (rest[0] == '[' || rest[0] == '{') && json.Valid(bytes.TrimSpace(rest)) {
			return rest
		}
		i := bytes.IndexByte(b[off:], '\n')
		if i < 0 {
			break
		}
		off += i + 1
	}
	return b
}
