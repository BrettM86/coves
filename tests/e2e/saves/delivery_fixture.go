//go:build e2e

package saves

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/bluesky-social/indigo/atproto/atcrypto"
	js "github.com/bluesky-social/jetstream-spaces/jetstream"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"Coves/internal/db/migrations"
	"Coves/tests/testkit"
)

type deliveryFixture struct {
	owner, post            string
	community              string
	account                *testkit.Account
	postCID                string
	reader                 *testkit.AppView
	writer                 *testkit.XRPCClient
	db                     *sql.DB
	server                 *exec.Cmd
	environment            []string
	broker, debug, archive string
	parent                 context.Context
	signInStart            time.Time
	archiveID              func(context.Context) (string, error)
	// Read the daemon's metrics and archive for this owner's bookmark key.
	observe func(ctx context.Context, key string) (deliveryEvidence, error)
}

type deliveryEvidence struct {
	archive                               string
	accountConnected, registered          bool
	acceptedUpdates, createSeq, deleteSeq uint64
}

func startDeliveryInstance(t *testing.T, prefix string) *deliveryFixture {
	t.Helper()
	setting := func(name string) string {
		v := os.Getenv(prefix + name)
		if v == "" {
			t.Fatalf("private stack missing %s%s", prefix, name)
		}
		return v
	}
	root := setting("SAVES_BROKER_URL")
	require.Equal(t, "0.7.3", os.Getenv("COVES_CI_PDS_VERSION"), "run inside the disposable private stack")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	app := testkit.NewAppView(t, testkit.WithAppViewURL(setting("APPVIEW_PUBLIC_URL")))
	f := &deliveryFixture{reader: app, parent: t.Context(), broker: root, debug: setting("SAVES_SPACES_DEBUG_ADDR")}
	if prefix != "" {
		for _, name := range []string{"PORT", "SERVER_DID", "SERVER_HANDLE", "SERVER_REPO_PASSWORD", "APPVIEW_PUBLIC_URL", "DATABASE_URL", "SAVES_BROKER_URL", "SAVES_BROKER_TOKEN_FILE", "SAVES_SPACES_DEBUG_ADDR"} {
			f.environment = append(f.environment, name+"="+setting(name))
		}
		f.environment = append(f.environment, "APPVIEW_URL="+app.BaseURL, "APPVIEW_PORT="+setting("PORT"))
	}
	pds := testkit.NewPDS(t)
	db, err := sql.Open("postgres", setting("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	migrationsProvider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = migrationsProvider.Up(ctx)
	require.NoError(t, err)
	daemon := testkit.NewXRPCClient(root)
	status := func(ctx context.Context) (string, error) {
		var s struct{ ArchiveID string }
		err := daemon.Query(ctx, "network.bsky.jetstream.spaces.getStatus", nil, &s)
		return s.ArchiveID, err
	}
	archive, err := status(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, archive)
	metrics, err := f.daemonMetrics(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), metrics["jetstream_ingest_next_seq"])
	_, err = db.ExecContext(ctx, `INSERT INTO saves_stream_checkpoints(origin,archive_id,cursor) VALUES ($1,$2,0)`, app.BaseURL, archive)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE saves_archive_admissions SET backfill_verified=true WHERE origin=$1 AND archive_id=$2`, app.BaseURL, archive)
	require.NoError(t, err)
	pds.CreateAccount(t, testkit.WithHandle(setting("SERVER_HANDLE")), testkit.WithPassword(setting("SERVER_REPO_PASSWORD")))
	f.db, f.archiveID, f.archive = db, status, archive
	t.Cleanup(func() {
		if f.server != nil {
			_ = f.server.Wait()
		}
	})
	f.startApp(t)
	return f
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	f := startDeliveryInstance(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	app, daemon, pds := f.reader, testkit.NewXRPCClient(f.broker), testkit.NewPDS(t)
	owner := pds.CreateAccount(t)
	writer := owner.XRPC()
	if err := writer.Procedure(ctx, "com.atproto.space.createSpace", map[string]any{"spaceType": "social.coves.feed.saves", "skey": "self", "policy": map[string]string{"$type": "com.atproto.personalspace.policy"}}, nil); err != nil {
		t.Fatalf("personal Space: HTTP %d", testkit.StatusOf(err))
	}
	f.signInStart = time.Now()
	token, err := app.SignInE(ctx, owner.Handle, owner.Password)
	require.NoError(t, err)
	reader := app.As(token)
	t.Log("ordinary HTTPS sign-in and independent PDS personal Space creation succeeded")
	var community struct{ DID string }
	if err := reader.Procedure(ctx, "social.coves.community.create", map[string]string{"name": "delivery", "description": "Delivery fixture"}, &community); err != nil {
		t.Fatalf("community: HTTP %d", testkit.StatusOf(err))
	}
	var post struct{ URI, CID string }
	if err := reader.Procedure(ctx, "social.coves.community.post.create", map[string]string{"community": community.DID, "title": "Delivery fixture", "content": "Public post"}, &post); err != nil {
		t.Fatalf("post: HTTP %d", testkit.StatusOf(err))
	}
	require.NotEmpty(t, post.URI)
	testkit.WaitFor(t, 30*time.Second, func() (bool, error) {
		m, err := f.daemonMetrics(ctx)
		return m["jetstream_spaces_account_connected"] == 1, err
	}, testkit.WithDescription("private daemon connected to v2 accounts"))
	t.Log("community and post created; daemon connected to v2 accounts")
	// Cold recovery runs on a minute ticker. Avoid spending the global
	// request budget polling both views while the initial import is hidden.
	testkit.WaitFor(t, 3*time.Minute, func() (bool, error) {
		var saved struct{ SyncState string }
		if err := reader.Query(ctx, "social.coves.actor.getSaved", nil, &saved); err != nil {
			var status *testkit.StatusError
			if errors.As(err, &status) && status.XRPCError == "ConsentRequired" {
				t.Fatalf("getSaved after ordinary sign-in: HTTP %d ConsentRequired", status.StatusCode)
			}
			t.Fatalf("getSaved after ordinary sign-in: HTTP %d", testkit.StatusOf(err))
		}
		return saved.SyncState == "ready", nil
	}, testkit.WithPollInterval(5*time.Second), testkit.WithDescription("initial Saved import ready"))
	// Account connection and registration can precede the archive data gate.
	testkit.WaitFor(t, time.Minute, func() (bool, error) {
		err := daemon.Procedure(ctx, "network.bsky.jetstream.spaces.planSnapshot", map[string]int{"beforeSeq": 1}, nil)
		if testkit.StatusOf(err) == http.StatusServiceUnavailable {
			return false, nil
		}
		return err == nil, err
	}, testkit.WithPollInterval(time.Second), testkit.WithDescription("private archive serving snapshots"))
	// Keep the two-view probes under the 100 requests/minute IP limit.
	// Allow both one-second controls to sample at full speed on a healthy run.
	client := *reader.HTTP
	client.Transport = deliveryReads{rate.NewLimiter(rate.Every(2*time.Second), 52)}
	reader.HTTP = &client
	f.owner, f.account, f.community = owner.DID, owner, community.DID
	f.post, f.postCID, f.reader, f.writer = post.URI, post.CID, reader, writer
	f.watchArchive(t)
	return f
}

func (f *deliveryFixture) watchArchive(t *testing.T) {
	owner := f.account
	// A snapshot alone excludes the unsealed segment. Follow the same archive
	// from zero through its live tail with an independent SDK subscription.
	sub, err := js.Subscribe(f.broker, js.WithSpaces(), js.WithAfterSeq(0), js.WithBatchSize(1), js.WithZstdCompression(false))
	require.NoError(t, err)
	var mu sync.Mutex
	events := map[string]deliveryEvidence{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for batch, err := range sub.Events(t.Context()) {
			if err != nil {
				return
			}
			for _, event := range batch.Events() {
				c := event.Commit
				if event.Space != "at:space/"+owner.DID+"/social.coves.feed.saves/self" || event.DID != owner.DID || c == nil || c.Collection != "social.coves.feed.bookmark" {
					continue
				}
				mu.Lock()
				e := events[c.Rkey]
				switch c.Operation {
				case js.OpCreate:
					e.createSeq = event.Seq
				case js.OpDelete:
					e.deleteSeq = event.Seq
				}
				events[c.Rkey] = e
				mu.Unlock()
			}
		}
	}()
	t.Cleanup(func() { _ = sub.Close(); <-done })
	f.observe = func(ctx context.Context, key string) (deliveryEvidence, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		mu.Lock()
		e := events[key]
		mu.Unlock()
		select {
		case <-done:
			return e, errors.New("private archive subscription closed")
		default:
		}
		m, err := f.daemonMetrics(ctx)
		if err != nil {
			return e, err
		}
		e.accountConnected = m["jetstream_spaces_account_connected"] == 1
		e.registered = m["jetstream_spaces_active_notify_registrations"] == 1
		e.acceptedUpdates = m[`jetstream_spaces_notifications_total{endpoint="com.atproto.space.notifySpaceUpdate",result="accepted"}`]
		e.archive, err = f.archiveID(ctx)
		return e, err
	}
}

type deliveryReads struct{ limiter *rate.Limiter }

func (d deliveryReads) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := d.limiter.Wait(req.Context()); err != nil {
		return nil, err
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (f *deliveryFixture) daemonMetrics(ctx context.Context) (map[string]uint64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+f.debug+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	resp, err := testkit.NewXRPCClient("").HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("metrics unavailable")
	}
	m := map[string]uint64{}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		name, value, _ := strings.Cut(scanner.Text(), " ")
		if n, err := strconv.ParseUint(value, 10, 64); err == nil {
			m[name] = n
		}
	}
	return m, scanner.Err()
}

func (f *deliveryFixture) startApp(t *testing.T) {
	for _, name := range []string{"ENCRYPTION_KEY", "SAVES_CREDENTIAL_KEY", "OAUTH_SEAL_SECRET", "CURSOR_SECRET"} {
		var secret [32]byte
		_, err := rand.Read(secret[:])
		require.NoError(t, err)
		f.environment = append(f.environment, name+"="+base64.StdEncoding.EncodeToString(secret[:]))
	}
	key, err := atcrypto.GeneratePrivateKeyP256()
	require.NoError(t, err)
	f.environment = append(f.environment, "OAUTH_CLIENT_PRIVATE_KEY="+key.Multibase())
	f.launch(t)
}

func (f *deliveryFixture) launch(t *testing.T) {
	cmd := exec.CommandContext(f.parent, "coves-server")
	cmd.Env = append(os.Environ(), f.environment...)
	cmd.Dir = "/src"
	require.NoError(t, cmd.Start())
	f.server = cmd
	f.reader.WaitHealthy(t, 30*time.Second)
}
