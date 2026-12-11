package manager

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	ocmetrics "github.com/mariusbertram/oc-mirror-operator/pkg/metrics"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/cosign"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/graph"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/worker"
	"github.com/regclient/regclient/types/errs"
)

// Image entry state constants used throughout the manager.
const (
	stateMirrored = "Mirrored"
	statePending  = "Pending"
	stateFailed   = "Failed"

	conditionReady            = "Ready"
	conditionUpgradePathReady = "UpgradePathReady"

	reasonNoUpgradePath         = "NoUpgradePath"
	reasonUpgradePathResolved   = "UpgradePathResolved"
	reasonCollectedWithWarnings = "CollectedWithWarnings"

	// defaultMaxRetries is the retry budget of an image before it is marked
	// permanently failed, unless MirrorTarget.spec.maxRetries overrides it.
	defaultMaxRetries = 10

	// retryBackoffBase and retryBackoffMax bound the exponential backoff
	// between retries of a failed image (see retryBackoff).
	retryBackoffBase = time.Minute
	retryBackoffMax  = time.Hour

	// maxFailedImageDetails caps the number of FailedImageDetail entries
	// written to ImageSet.status to bound the overall status object size.
	// When more images are permanently failed, a summary is appended to the
	// Ready condition message.
	maxFailedImageDetails = 20
)

// Timeouts bounding the manager's own network calls. None of the regclient,
// Cincinnati or cosign calls made by the manager carry a deadline of their
// own, so a single stalled TCP connection to a registry (half-open
// connection, proxy swallowing the response, …) would otherwise block
// forever. For the drift sweep that meant driftSweepRunning never went back
// to false and no further sweep ever started, so images that disappeared
// from the target registry were never re-mirrored; for a resolve it meant
// the whole reconcile loop stopped (no dispatching, no flushing, no
// recollect/force-resync handling).
// driftCheckTimeout bounds the network calls (CheckExist, upstream digest
// resolution, cosign signature lookup) made for one destination during a
// drift sweep. A variable only so tests can shorten it.
var driftCheckTimeout = 2 * time.Minute

const (
	// resolveTimeout bounds one ImageSet's resolution in reconcile() Phase B
	// (Cincinnati graph, catalog download/filtering, graph image build). A
	// timed-out resolve is treated like any other resolve error and retried
	// on the next tick.
	resolveTimeout = time.Hour

	// livenessStaleAfter is how long the reconcile loop may go without a
	// heartbeat before /healthz reports the manager as unhealthy so the
	// kubelet restarts it. Must comfortably exceed resolveTimeout, the
	// longest single step between two heartbeats.
	livenessStaleAfter = resolveTimeout + 30*time.Minute

	// workerPendingTimeout is how long a worker pod may stay in the Pending
	// phase (unschedulable, image pull back-off, missing Secret, …) before
	// the manager gives up on it, deletes it and returns its images to the
	// Pending state for a fresh dispatch. Without this, a stuck pod keeps its
	// images (and, at the default concurrency of 1, the only worker slot)
	// reserved in inProgress forever.
	workerPendingTimeout = 15 * time.Minute

	// shouldMirrorLockWait bounds how long /should-mirror waits for m.mu
	// before answering 200 (fail open) — well below the worker's request
	// timeout (worker.ShouldMirrorTimeout).
	shouldMirrorLockWait = 2 * time.Second

	// workerImageBudget is the worst-case time a worker needs per image
	// (worker.ImageBudget: every copy attempt timing out, the back-off
	// between them and the digest verification), rounded up to whole
	// 5 minutes. Multiplied by the batch size it becomes the worker pod's
	// activeDeadlineSeconds, so a hung worker is eventually failed by the
	// kubelet and its images re-queued.
	workerImageBudget    = (worker.ImageBudget + workerBudgetRounding - 1) / workerBudgetRounding * workerBudgetRounding
	workerBudgetRounding = 5 * time.Minute
)

// WorkerStatusRequest is the body of a worker's POST /status report.
type WorkerStatusRequest = worker.StatusRequest

// BatchItem describes a single image to be mirrored within a worker batch.
type BatchItem = worker.BatchItem

// shutdownFlushTimeout bounds the final state flush. Together with the status
// API's 5 s drain it stays below the pod's 30 s termination grace period.
const shutdownFlushTimeout = 15 * time.Second

type MirrorManager struct {
	Client         client.Client
	Clientset      kubernetes.Interface
	TargetName     string
	Namespace      string
	Scheme         *runtime.Scheme
	Image          string
	mirrorClient   *mirrorclient.MirrorClient
	authConfigPath string // path to Docker config for creating fresh clients
	clientCache    *mirrorclient.ClientCache
	// insecureHosts holds the target registry host while the MirrorTarget
	// sets spec.insecure (see setTargetInsecureHosts), so the manager's own
	// registry clients (drift check, signature lookup) speak HTTP-first to
	// an insecure target like the workers do. Read lock-free by the
	// background drift sweep.
	insecureHosts atomic.Pointer[[]string]

	workerToken string

	// urgentFlush is signalled (non-blocking) whenever a worker completion
	// arrives so the reconcile loop runs immediately instead of waiting for
	// the 30-second ticker.
	urgentFlush chan struct{}

	// statusQueue holds worker /status reports that have been acknowledged
	// but not yet applied to the in-memory state — see handleStatusUpdate.
	// Protected by statusMu (never held together with a blocking wait on
	// mu), drained under mu by drainStatusQueueLocked.
	statusMu    sync.Mutex
	statusQueue []WorkerStatusRequest

	// graphRetries tracks consecutive graph-data image build failures per
	// ImageSet so persistent failures back off instead of retrying every
	// reconcile tick. Protected by graphMu (leaf lock, never held across I/O).
	graphMu      sync.Mutex
	graphRetries map[string]graphRetryState

	// buildGraphImage builds and pushes the Cincinnati graph-data image for mt.
	// When nil, defaults to graph.New(m.registryClientFor(mt)).BuildAndPush.
	// Overridden in unit tests.
	buildGraphImage func(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) (string, error)

	// State in memory — protected by mu
	mu         sync.RWMutex
	inProgress map[string]string // dest → podName
	// pruneArchitectures and retainArchByRepo are the architecture prune
	// policy (cleanup-policy=Delete) and the per-repository retain sets of
	// the latest reconcile tick; a worker confirms its prune plan against
	// them right before deleting (see handleShouldMirror).
	pruneArchitectures bool
	retainArchByRepo   map[string][]string
	// archPlanImageSets identifies (UID and generation) the ImageSets of
	// this MirrorTarget that retainArchByRepo was computed from; a prune is
	// only confirmed while the live ImageSets still match them.
	archPlanImageSets map[string]planImageSet
	mirrored          map[string]bool       // dest → true once successfully mirrored
	imageState        imagestate.ImageState // dest → entry, merged across all ImageSets on this target
	// owners tracks which ImageSet(s) each destination in imageState currently
	// belongs to. It is the in-memory analogue of the on-disk partitioning
	// (each ImageSet's own state ConfigMap + the shared-image index) — kept
	// out-of-band rather than on ImageEntry so imageState can stay a single
	// dest-keyed map for O(1) worker status/should-mirror lookups regardless
	// of how many ImageSets reference a destination.
	owners map[string][]string
	// ownerMeta holds, per destination and owning ImageSet, the spec
	// metadata (Origin/EntrySig/OriginRef/IsBundleImage) that ImageSet's
	// resolve produced it with — see specMeta. Each owner's view
	// (filterByImageSetLocked) and state ConfigMap use its own copy.
	ownerMeta map[string]map[string]specMeta
	// catalogDigests holds, per ImageSet, the catalog-digest cache
	// annotations (mirrorv1alpha1.CatalogDigestAnnotationKey → token) that the
	// ImageSet's entries in imageState were resolved from. Flushed into the
	// same ConfigMap write as those entries (imagestate.CatalogDigestsAnnotation)
	// so the controller always pins a catalog build to a digest whose images
	// it can see — never to a digest resolved moments ago whose Pending
	// entries haven't been flushed yet.
	catalogDigests map[string]map[string]string
	// triggers holds, per ImageSet, the one-shot annotation values (recollect,
	// force-resync) this MirrorTarget has handled and the marker of its last
	// honored recollect. Several MirrorTargets may mirror the same ImageSet,
	// so a manager never removes those annotations: it records what it
	// handled in its own entry of ImageSet.status.targets (Phase G), and the
	// ImageSet controller removes an annotation once every target has.
	triggers map[string]triggerState
	// saveFailures holds, per ImageSet, why its state could not be saved on
	// the last flush (#296). While set, Phase G publishes only the failure:
	// counts, observed generation and handled triggers stay at what was
	// last saved, so nothing is reported that a restart would lose.
	saveFailures map[string]string
	// pathPolicyFailures remembers the last path-depth policy/override/
	// collision error per ImageSet so we surface Ready=False without
	// re-probing upstream registries until the ImageSet or MirrorTarget changes.
	pathPolicyFailures map[string]pathPolicyFailure
	// unpublishedResolves records resolves whose result is not published in
	// the ImageSet status yet (Phase G publishes it once the state is saved),
	// with the generation they resolved; see unpublishedResolve.
	unpublishedResolves map[string]unpublishedResolve
	// upgradePaths tracks per-ImageSet cross-major upgrade path resolution
	// state (whether cross-major channels were detected and any NoUpgradePath
	// warnings) so Phase G publishes an UpgradePathReady condition and visible
	// Ready warning instead of claiming the mirror is upgrade-ready.
	// resolveProblems holds, per ImageSet, the catalogs its latest resolve
	// could not use and why (see setResolveProblemsLocked).
	resolveProblems map[string][]string
	upgradePaths    map[string]upgradePathState
	// pendingOrphans buffers destinations that lost their last owner until
	// the pending-orphans ConfigMap has them. The state is not flushed while
	// they are unsaved, so the owning state ConfigMaps keep listing them and
	// a restarted manager derives them again (#296).
	pendingOrphans imagestate.ImageState
	lastDriftCheck time.Time // last time a drift-check sweep was started
	stateDirty     bool      // true when imageState/owners has unsaved changes
	// stateLoaded is true once every state ConfigMap was read successfully, so
	// imageState may be written back on shutdown (see flushOnShutdown).
	stateLoaded bool
	// reconciledImageSets is spec.imageSets as of the latest reconcile.
	reconciledImageSets []string
	summaryWritten      bool // true once the MirrorTarget summary ConfigMap was written
	statusDirty         bool // true when ImageSet.status needs a Kubernetes write

	// driftSweepRunning is true while a background drift-check sweep (see
	// startDriftSweepLocked) is in flight, so reconcile() doesn't launch a
	// second overlapping one. The sweep itself runs outside reconcile()'s
	// call stack — reconcile() only ever holds m.mu for as long as it takes
	// to snapshot which destinations to check or apply one result, never for
	// the CheckExist network calls themselves, so it stays responsive
	// (dispatching new worker batches, handling status callbacks) for the
	// entire, potentially hours-long, duration of a large sweep.
	driftSweepRunning bool

	// requireSignedByIS records, per ImageSet of this target, whether
	// Mirror.RequireSignedImages is set, as of the latest reconcile. The map
	// is replaced, never modified, so a running sweep may keep reading it.
	requireSignedByIS map[string]bool

	// heartbeat holds the UnixNano timestamp of the reconcile loop's last
	// sign of life (see touchHeartbeat). Read lock-free by the /healthz
	// liveness endpoint, which must keep answering while reconcile() holds
	// m.mu.
	heartbeat atomic.Int64

	// maxRetries is the effective MirrorTarget.spec.maxRetries (default
	// defaultMaxRetries), refreshed at the start of every reconcile.
	// Protected by mu.
	maxRetries int

	// statusAPIReady is true while the worker status API (/status,
	// /should-mirror) is listening — set by runStatusAPI once the listener
	// is bound, which in Run() happens only after the worker token bootstrap
	// and the in-progress recovery. Read by the /readyz readiness endpoint.
	statusAPIReady atomic.Bool
}

func New(targetName, namespace string, scheme *runtime.Scheme) (*MirrorManager, error) {
	cfg, err := config.GetConfig()
	if err != nil {
		return nil, err
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}

	image := os.Getenv("WORKER_IMAGE")
	if image == "" {
		// fallback for backward compatibility
		image = os.Getenv("OPERATOR_IMAGE")
	}
	if image == "" {
		return nil, fmt.Errorf("WORKER_IMAGE environment variable is required but not set")
	}

	authConfigPath := os.Getenv("DOCKER_CONFIG")
	return NewWithClients(c, cs, targetName, namespace, image, authConfigPath, scheme), nil
}

func NewWithClients(c client.Client, cs kubernetes.Interface, targetName, namespace, image, authConfigPath string, scheme *runtime.Scheme) *MirrorManager {
	mc := mirrorclient.NewMirrorClient(nil, authConfigPath)

	return &MirrorManager{
		Client:         c,
		Clientset:      cs,
		TargetName:     targetName,
		Namespace:      namespace,
		Scheme:         scheme,
		Image:          image,
		mirrorClient:   mc,
		authConfigPath: authConfigPath,
		clientCache:    mirrorclient.NewClientCache(),
		urgentFlush:    make(chan struct{}, 1),
		// workerToken is populated lazily by ensureWorkerTokenSecret() in Run().
		inProgress: make(map[string]string),
		mirrored:   make(map[string]bool),
		imageState: make(imagestate.ImageState),
		owners:     make(map[string][]string),
	}
}

// workerTokenSecretName returns the Secret name used to persist the worker
// bearer token across manager restarts.
func (m *MirrorManager) workerTokenSecretName() string {
	return m.TargetName + "-worker-token"
}

// ensureWorkerTokenSecret loads the worker bearer token from a dedicated Secret
// or creates the Secret with a freshly generated 32-byte token if it does not
// yet exist. Persisting the token in a Secret avoids leaking it via plain
// `env.value` in worker pod specs (which any user with `pods/get` could read)
// and lets worker pods that survive a manager restart keep authenticating with
// the same token.
func (m *MirrorManager) ensureWorkerTokenSecret(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) error {
	name := m.workerTokenSecretName()

	existing := &corev1.Secret{}
	getErr := m.Client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, existing)
	if getErr == nil {
		tok, ok := existing.Data["token"]
		if !ok || len(tok) == 0 {
			return fmt.Errorf("worker token secret %s exists but has no 'token' key", name)
		}
		m.workerToken = string(tok)
		return nil
	}
	if !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("get worker token secret: %w", getErr)
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return fmt.Errorf("generate worker token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: m.Namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"token": []byte(token),
		},
	}
	if mt != nil {
		if err := controllerutil.SetControllerReference(mt, sec, m.Scheme); err != nil {
			return fmt.Errorf("set owner on worker token secret: %w", err)
		}
	}
	if err := m.Client.Create(ctx, sec); err != nil {
		return fmt.Errorf("create worker token secret: %w", err)
	}
	m.workerToken = token
	return nil
}

func (m *MirrorManager) Run(ctx context.Context) error {
	oclog.Printf("Starting Mirror Manager for %s in namespace %s\n", m.TargetName, m.Namespace)

	// Load (or create) the worker bearer token from its Secret. We need the
	// MirrorTarget object as the OwnerReference so the Secret is GC'd when the
	// MirrorTarget is deleted.
	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: m.TargetName, Namespace: m.Namespace}, mt); err != nil {
		return fmt.Errorf("load MirrorTarget for token bootstrap: %w", err)
	}
	if err := m.ensureWorkerTokenSecret(ctx, mt); err != nil {
		return fmt.Errorf("worker token bootstrap: %w", err)
	}

	// Rebuild in-progress state from any worker pods that survived a manager restart.
	if err := m.syncInProgressFromPods(ctx); err != nil {
		oclog.Printf("Warning: could not sync in-progress state from pods: %v\n", err)
	}

	// Start Status API Server (internal, port 8080)
	// Workers POST status updates here and query should-mirror decisions
	statusAPIDone := make(chan struct{})
	go func() {
		defer close(statusAPIDone)
		m.runStatusAPI(ctx)
	}()

	// Start Prometheus metrics endpoint (port 9090)
	go m.runMetricsServer(ctx)

	// Run reconcile once immediately on startup, then every 30s.
	if err := m.reconcile(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error reconciling: %v\n", err)
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Worker reports acknowledged while the API drains must be part
			// of the final flush.
			<-statusAPIDone
			m.flushOnShutdown(ctx)
			return nil
		case <-m.urgentFlush:
			// A worker completion arrived — flush state immediately without
			// waiting for the full 30-second tick. Drain the ticker so the
			// next tick resets from now rather than firing immediately after.
			select {
			case <-ticker.C:
			default:
			}
			ticker.Reset(30 * time.Second)
			if err := m.reconcile(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "Error reconciling: %v\n", err)
			}
		case <-ticker.C:
			if err := m.reconcile(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "Error reconciling: %v\n", err)
			}
		}
	}
}

// syncInProgressFromPods rebuilds m.inProgress from existing worker pods so that
// a manager restart does not re-dispatch images that are already being mirrored.
// It also deletes any completed/failed worker pods left over from a previous run.
func (m *MirrorManager) syncInProgressFromPods(ctx context.Context) error {
	pods, err := m.Clientset.CoreV1().Pods(m.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("app=oc-mirror-worker,mirrortarget=%s", m.TargetName),
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			oclog.Printf("Cleaning up finished worker pod %s (%s)\n", pod.Name, pod.Status.Phase)
			_ = m.Clientset.CoreV1().Pods(m.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
			continue
		}
		// New multi-dest annotation (batch mode)
		if destsJSON, ok := pod.Annotations["mirror.openshift.io/destinations"]; ok && destsJSON != "" {
			var dests []string
			if json.Unmarshal([]byte(destsJSON), &dests) == nil {
				for _, dest := range dests {
					m.inProgress[dest] = pod.Name
					oclog.Printf("Recovered in-progress worker %s for %s\n", pod.Name, dest)
				}
				continue
			}
		}
		// Backward compat: legacy single-dest annotation
		if dest, ok := pod.Annotations["mirror.openshift.io/destination"]; ok && dest != "" {
			m.inProgress[dest] = pod.Name
			oclog.Printf("Recovered in-progress worker %s for %s\n", pod.Name, dest)
		}
	}
	return nil
}

func (m *MirrorManager) runMetricsServer(ctx context.Context) {
	mux := http.NewServeMux()
	mux.Handle("/", ocmetrics.NewManagerMetricsHandler())
	mux.HandleFunc("/healthz", m.handleHealthz)
	mux.HandleFunc("/readyz", m.handleReadyz)

	server := &http.Server{
		Addr:              ":9090",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		oclog.Println("Manager metrics server started on :9090")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			oclog.Printf("Metrics server failed: %v\n", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
}

// touchHeartbeat records that the reconcile loop is alive.
func (m *MirrorManager) touchHeartbeat() {
	m.heartbeat.Store(time.Now().UnixNano())
}

// handleHealthz is the manager's liveness endpoint. It reports 503 once the
// reconcile loop has not produced a heartbeat for livenessStaleAfter, i.e.
// it is stuck somewhere no timeout covers, so the kubelet restarts the pod
// instead of it silently never mirroring (or re-mirroring) anything again.
// Before the first heartbeat (startup) it reports healthy.
func (m *MirrorManager) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	last := m.heartbeat.Load()
	if last != 0 {
		if since := time.Since(time.Unix(0, last)); since > livenessStaleAfter {
			http.Error(w, fmt.Sprintf("reconcile loop stalled: no heartbeat for %s", since.Round(time.Second)), http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// handleReadyz is the manager's readiness endpoint. It reports 503 until the
// worker status API is listening (so the <mt>-manager Service never routes
// worker callbacks to a manager that is still bootstrapping), and again once
// the reconcile loop has stalled (see handleHealthz), so a stuck manager is
// taken out of the Service before the liveness probe restarts it.
//
// Readiness deliberately does not wait for the first reconcile: that can
// include a long initial resolve, during which workers that survived a
// manager restart must still be able to report their results.
func (m *MirrorManager) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if !m.statusAPIReady.Load() {
		http.Error(w, "worker status API not listening yet", http.StatusServiceUnavailable)
		return
	}
	if last := m.heartbeat.Load(); last != 0 {
		if since := time.Since(time.Unix(0, last)); since > livenessStaleAfter {
			http.Error(w, fmt.Sprintf("reconcile loop stalled: no heartbeat for %s", since.Round(time.Second)), http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (m *MirrorManager) runStatusAPI(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", m.handleStatusUpdate)
	mux.HandleFunc("/should-mirror", m.handleShouldMirror)

	server := &http.Server{
		Addr:              ":8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		oclog.Printf("Status API server failed: %v\n", err)
		return
	}
	m.statusAPIReady.Store(true)
	defer m.statusAPIReady.Store(false)
	go func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			oclog.Printf("Status API server failed: %v\n", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
}

func (m *MirrorManager) handleStatusUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	authHeader := r.Header.Get("Authorization")
	expected := "Bearer " + m.workerToken
	// Constant-time comparison prevents timing side-channels that could leak
	// the token byte-by-byte to an attacker probing the status endpoint.
	if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	defer func() { _ = r.Body.Close() }()

	var req WorkerStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	start := time.Now()
	oclog.Printf("Received status update from %s for %s\n", req.PodName, req.Destination)

	// Queue the report instead of applying it under m.mu directly: a
	// reconcile tick holds m.mu across Kubernetes API calls (ConfigMap
	// flushes, ImageSet status writes, pod creation), and a worker waiting
	// behind it would time out and give up on its report, silently losing
	// a finished mirror. Enqueueing needs only the small statusMu, and the
	// 200 below is sent only after the report is queued, so every
	// acknowledged report is applied before the manager can observe the
	// worker pod as finished (cleanupFinishedWorkers drains the queue before
	// acting on finished pods).
	m.enqueueStatus(req)
	if m.mu.TryLock() {
		m.drainStatusQueueLocked()
		m.mu.Unlock()
	}

	// Signal the reconcile loop to run immediately instead of waiting for
	// the 30-second ticker; it also drains whatever could not be applied
	// above. Non-blocking send: if a signal is already queued (channel
	// capacity = 1) we skip — the pending reconcile will pick this up.
	select {
	case m.urgentFlush <- struct{}{}:
	default:
	}

	ocmetrics.ManagerStatusCallbackDurationSeconds.WithLabelValues(m.TargetName).Observe(time.Since(start).Seconds())
	w.WriteHeader(http.StatusOK)
}

// enqueueStatus appends a worker report to the status queue. Needs only
// statusMu, never m.mu.
func (m *MirrorManager) enqueueStatus(req WorkerStatusRequest) {
	m.statusMu.Lock()
	m.statusQueue = append(m.statusQueue, req)
	m.statusMu.Unlock()
}

// queuedSuccess reports whether a successful report for dest is waiting in
// the status queue.
func (m *MirrorManager) queuedSuccess(dest string) bool {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	for _, req := range m.statusQueue {
		if req.Destination == dest && req.Error == "" {
			return true
		}
	}
	return false
}

// drainStatusQueueLocked applies every queued worker report in arrival
// order. Caller must hold m.mu.
func (m *MirrorManager) drainStatusQueueLocked() {
	m.statusMu.Lock()
	queued := m.statusQueue
	m.statusQueue = nil
	m.statusMu.Unlock()
	for _, req := range queued {
		m.applyStatusLocked(req)
	}
}

// applyStatusLocked applies one worker report to the in-memory state.
// Caller must hold m.mu.
func (m *MirrorManager) applyStatusLocked(req WorkerStatusRequest) {
	imageset := ""
	if names := m.owners[req.Destination]; len(names) > 0 {
		imageset = names[0]
	}

	// A report for a source the destination no longer has — a copy that
	// was still running when the ImageSet changed the image behind the same
	// destination — says nothing about the current source (#298). It only
	// frees the destination for the copy of the new source.
	if entry, ok := m.imageState[req.Destination]; ok && sourceReplaced(&imagestate.ImageEntry{Source: req.Source}, entry) {
		oclog.Printf("Ignoring a result for %s: it was for source %s, the destination now holds %s\n",
			req.Destination, req.Source, entry.Source)
		delete(m.inProgress, req.Destination)
		return
	}

	if req.Reconcile {
		m.applyReconcileStatusLocked(req)
		delete(m.inProgress, req.Destination)
		m.statusDirty = true
		return
	}

	if req.Error != "" {
		m.setImageStateLocked(req.Destination, stateFailed, req.Error)
		ocmetrics.ManagerImagesFailedTotal.WithLabelValues(m.TargetName, imageset).Inc()
	} else {
		// Only for destinations still in the working set: a late report for
		// an entry dropped meanwhile (e.g. its ImageSet was removed) must not
		// leave a stale fast-path flag that would flip the entry to Mirrored
		// unchecked if it is ever added back.
		if _, known := m.imageState[req.Destination]; known {
			m.mirrored[req.Destination] = true
		}
		m.setImageStateLocked(req.Destination, stateMirrored, "")
		if entry, ok := m.imageState[req.Destination]; ok {
			// Behind a tag this may be another image than the one verified.
			entry.SignatureVerified = false
			m.recordArchitecturesLocked(entry, req.Architectures)
		}
		// Record the digest the worker actually mirrored as the drift-check
		// baseline for tag-referenced additional images (see
		// sourceDigestNoLock/applySourceDigestLocked) — free, since the worker already
		// resolves it to verify the copy. setImageStateLocked's idempotency
		// check can early-return without this running again on a duplicate
		// callback, but SourceDigest doesn't change between duplicates either.
		if entry, ok := m.imageState[req.Destination]; ok && entry.Origin == imagestate.OriginAdditional && req.Digest != "" {
			entry.SourceDigest = req.Digest
			m.stateDirty = true
		}
		ocmetrics.ManagerImagesMirroredTotal.WithLabelValues(m.TargetName, imageset).Inc()
	}

	// Remove from in-progress tracking. The pod itself is cleaned up by
	// cleanupFinishedWorkers() once it reaches Succeeded/Failed, so that
	// other batch items in the same pod can continue reporting.
	delete(m.inProgress, req.Destination)
	m.statusDirty = true
}

// handleShouldMirror lets a worker check, just before mirroring an image,
// whether the image is still required by any ImageSet on this MirrorTarget.
// This prevents wasting work when the user shrinks an ImageSet (removed
// operator, narrowed version range) while a worker batch is still in flight.
//
// Responses:
//
//	200 OK    — image is still pending or failed (worker should mirror it);
//	            with reconcile=1: image is Mirrored (worker should reconcile
//	            its architectures)
//	410 Gone  — image is already Mirrored (with reconcile=1: no longer
//	            Mirrored) or no longer in any state (worker MUST skip it)
//	401 Unauthorized — bad/missing Bearer token
//	400 Bad Request  — missing dest query parameter
//
// The decision is taken under the manager mutex against the most recently
// reconciled state cache. Worst-case latency between user-edit and the
// worker honouring it is one reconcile cycle (≈30 s). If the mutex stays
// held (a reconcile tick blocked on the API server) for longer than
// shouldMirrorLockWait, the handler answers 200 rather than keep the worker
// waiting: the check is an optimisation, and the worker fails open anyway
// once its own request times out.
func (m *MirrorManager) handleShouldMirror(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	authHeader := r.Header.Get("Authorization")
	expected := "Bearer " + m.workerToken
	if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	dest := r.URL.Query().Get("dest")
	if dest == "" {
		http.Error(w, "missing dest", http.StatusBadRequest)
		return
	}

	reconcile := r.URL.Query().Get("reconcile") == "1"
	if prune, ok := r.URL.Query()["prune"]; ok {
		m.handleConfirmPrune(w, r, dest, strings.Split(prune[0], ","))
		return
	}
	if !reconcile && m.queuedSuccess(dest) {
		w.WriteHeader(http.StatusGone)
		return
	}
	if !m.tryRLockFor(shouldMirrorLockWait) {
		w.WriteHeader(http.StatusOK)
		return
	}
	defer m.mu.RUnlock()

	entry, ok := m.imageState[dest]
	if !ok {
		// Not present in consolidated state → removed from spec.
		w.WriteHeader(http.StatusGone)
		return
	}
	// An architecture reconcile (reconcile=1) is for Mirrored images only;
	// once the image left Mirrored, a regular mirror takes over.
	if (entry.State == stateMirrored) != reconcile {
		w.WriteHeader(http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// tryRLockFor tries to read-lock m.mu for up to wait. It reports whether the
// lock was acquired; the caller must then RUnlock it.
func (m *MirrorManager) tryRLockFor(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if m.mu.TryRLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cleanupFinishedWorkers removes completed/failed worker pods.
// First it handles tracked pods in m.inProgress (resetting Failed images to
// Pending), then it sweeps for any orphaned finished pods that fell out of
// tracking (e.g. due to a manager restart).
// API calls (Get/Delete/List) are intentionally performed *outside* m.mu so
// network I/O does not block reconcile or status callbacks.
// Caller must NOT hold m.mu.
func (m *MirrorManager) cleanupFinishedWorkers(ctx context.Context) {
	// 1. Snapshot tracked pods under the lock.
	m.mu.Lock()
	snapshot := make(map[string]string, len(m.inProgress))
	for dest, podName := range m.inProgress {
		snapshot[dest] = podName
	}
	m.mu.Unlock()

	type finished struct {
		dest, podName string
		phase         corev1.PodPhase
	}
	done := make([]finished, 0, len(snapshot))
	deletedPods := map[string]struct{}{}

	// Fetch all worker pods in one go
	pods, err := m.Clientset.CoreV1().Pods(m.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("app=oc-mirror-worker,mirrortarget=%s", m.TargetName),
	})
	if err != nil {
		// If List fails, we log and return, as we can't reliably update states or delete pods
		oclog.Printf("Failed to list worker pods: %v\n", err)
		return
	}

	podsByName := make(map[string]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		podsByName[pod.Name] = pod
	}

	for dest, podName := range snapshot {
		pod, found := podsByName[podName]
		if !found {
			// Pod is gone (or unreachable) – drop from tracking.
			done = append(done, finished{dest: dest, podName: podName, phase: corev1.PodFailed})
			done[len(done)-1].phase = "" // signal "missing"
			continue
		}
		if workerPodStuckPending(pod, time.Now()) {
			// Treat like a failed pod: its images go back to Pending and the
			// pod is deleted below.
			done = append(done, finished{dest: dest, podName: podName, phase: corev1.PodFailed})
			continue
		}
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			continue
		}
		done = append(done, finished{dest: dest, podName: podName, phase: pod.Status.Phase})
	}

	// 2. Mutate state under the lock.
	if len(done) > 0 {
		m.mu.Lock()
		// Apply queued worker reports first: a pod that reported every
		// image before exiting must not have them reset or re-dispatched
		// just because its reports are still waiting in the queue.
		m.drainStatusQueueLocked()
		for _, f := range done {
			// Only drop if the entry still maps to the same pod (avoid
			// racing with a freshly scheduled worker that reused the dest).
			if cur, ok := m.inProgress[f.dest]; ok && cur == f.podName {
				delete(m.inProgress, f.dest)
				if f.phase == corev1.PodFailed {
					if entry, ok := m.imageState[f.dest]; ok && entry.State == stateMirrored {
						// An architecture reconcile: the image itself is
						// still mirrored, so only back off the reconcile.
						oclog.Printf("Worker pod %s reconciling architectures of %s failed without reporting\n", f.podName, f.dest)
						m.archBackoffLocked(entry)
						continue
					}
					oclog.Printf("Worker pod %s for %s failed or got stuck without reporting; resetting to Pending\n", f.podName, f.dest)
					m.setImageStateLocked(f.dest, statePending, "")
				}
			}
		}
		ocmetrics.ManagerActiveWorkers.WithLabelValues(m.TargetName).Set(float64(len(m.inProgress)))
		m.mu.Unlock()
	}

	// 3. Delete finished pods (deduplicated, no lock held).
	for _, f := range done {
		if f.phase == "" {
			continue // already missing
		}
		if _, already := deletedPods[f.podName]; already {
			continue
		}
		if pod := podsByName[f.podName]; pod != nil && workerPodStuckPending(pod, time.Now()) {
			oclog.Printf("Deleting worker pod %s: stuck in Pending for more than %s\n", f.podName, workerPendingTimeout)
		}
		_ = m.Clientset.CoreV1().Pods(m.Namespace).Delete(ctx, f.podName, metav1.DeleteOptions{})
		deletedPods[f.podName] = struct{}{}
	}

	// 4. Sweep for any orphaned finished worker pods not in m.inProgress.
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			continue
		}
		if _, already := deletedPods[pod.Name]; already {
			continue
		}
		oclog.Printf("Cleaning up orphaned worker pod %s (%s)\n", pod.Name, pod.Status.Phase)
		_ = m.Clientset.CoreV1().Pods(m.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
	}
}

// workerPodStuckPending reports whether pod has been in the Pending phase
// (never started running) for longer than workerPendingTimeout.
func workerPodStuckPending(pod *corev1.Pod, now time.Time) bool {
	if pod.Status.Phase != corev1.PodPending || pod.CreationTimestamp.IsZero() {
		return false
	}
	return now.Sub(pod.CreationTimestamp.Time) > workerPendingTimeout
}

// workerActiveDeadlineSeconds returns the activeDeadlineSeconds for a worker
// pod mirroring batchLen images (see workerImageBudget).
func workerActiveDeadlineSeconds(batchLen int) int64 {
	if batchLen < 1 {
		batchLen = 1
	}
	return int64(batchLen) * int64(workerImageBudget/time.Second)
}

// checkExistNoLock calls CheckExist for dest using the cached client. If the
// call fails with an HTTP 400 — bearer token scope too large for HAProxy/
// nginx proxies fronting some registries (e.g. Quay's nginx rejects tokens >
// ~8 KB once accumulated across enough repositories) — the cached client is
// discarded and the check is retried once against a fresh client with an
// empty token scope, since the accumulated scope, not the image itself, is
// almost always the cause.
//
// Unlike the rest of the manager's helpers, this does NOT touch m.mu at all:
// it is called concurrently by the background drift sweep (see
// startDriftSweepLocked) across many goroutines at once, purely to perform
// the network call. Callers apply the result under the lock separately.
func (m *MirrorManager) checkExistNoLock(ctx context.Context, dest string) (bool, error) {
	// Use cached client; ClientCache automatically refreshes every 5 minutes
	// to prevent auth token scope accumulation.
	checkClient, _ := m.clientCache.GetOrCreate(m.targetInsecureHosts(), m.authConfigPath)
	exists, checkErr := checkClient.CheckExist(ctx, dest)
	if checkErr == nil || !errors.Is(checkErr, errs.ErrHTTPStatus) || !strings.Contains(checkErr.Error(), "400") {
		return exists, checkErr
	}

	freshClient, _ := m.clientCache.RefreshClient(m.targetInsecureHosts(), m.authConfigPath)
	return freshClient.CheckExist(ctx, dest)
}

// driftSweepConcurrency bounds how many destinations the background drift
// sweep checks in parallel. It matches regclient's per-registry request limit
// (config.Host.ReqConcurrent, default 3), which caps the manager's shared
// client anyway: every check beyond that only queues inside regclient, and
// since each check's driftCheckTimeout starts before it gets a request slot,
// the time spent in that queue (plus regclient's per-host backoff after 429s
// or 5xx) made checks against a busy registry fail with "context deadline
// exceeded" although the registry would have answered.
const driftSweepConcurrency = 3

// startDriftSweepLocked launches an asynchronous drift-check sweep over every
// currently Mirrored or PermanentlyFailed entry, unless one is already
// running. Caller must hold m.mu; the actual CheckExist calls happen in
// background goroutines that only briefly re-acquire m.mu per destination to
// read a snapshot and apply results — the sweep never blocks reconcile()'s
// own call stack.
//
// This replaces a previous design where the entire sweep ran inline inside a
// single reconcile() call: for a MirrorTarget with tens of thousands of
// images, that could take hours, during which Phase E (dispatching new
// worker batches) never ran even with idle worker capacity — mirroring
// progress visibly stalled for the whole sweep. Running it in the
// background instead means reconcile() keeps ticking normally (new pending
// images keep getting dispatched, status callbacks keep being handled)
// while the sweep makes progress concurrently, and results are applied
// incrementally as each check completes.
func (m *MirrorManager) startDriftSweepLocked(ctx context.Context, requireSignedByIS map[string]bool) {
	if m.driftSweepRunning {
		return
	}
	destinations := make([]string, 0, len(m.imageState))
	for dest, entry := range m.imageState {
		if entry == nil {
			continue
		}
		if entry.State == stateMirrored || (entry.State == stateFailed && entry.PermanentlyFailed) {
			destinations = append(destinations, dest)
		}
	}
	if len(destinations) == 0 {
		return
	}
	m.driftSweepRunning = true
	oclog.Printf("CheckExist: starting background drift sweep for %d images\n", len(destinations))
	go m.runDriftSweep(ctx, destinations, requireSignedByIS)
}

// startSignatureChecksLocked launches a background check of every Mirrored
// image that must be signed and has not been verified yet, unless a sweep is
// already running (that one covers them, or the next tick does). Without it an
// unsigned image would count as fine until the next drift sweep. Caller must
// hold m.mu.
func (m *MirrorManager) startSignatureChecksLocked(ctx context.Context) {
	if m.driftSweepRunning {
		return
	}
	var destinations []string
	for dest, entry := range m.imageState {
		if entry != nil && entry.State == stateMirrored && needsSignatureCheck(dest, entry, m.owners[dest], m.requireSignedByIS) {
			destinations = append(destinations, dest)
		}
	}
	if len(destinations) == 0 {
		return
	}
	m.driftSweepRunning = true
	oclog.Printf("Checking the signatures of %d images\n", len(destinations))
	go m.runDriftSweep(ctx, destinations, m.requireSignedByIS)
}

// runDriftSweep checks every destination in destinations against the target
// registry, bounded to driftSweepConcurrency in flight at once, and applies
// each result to the shared imagestate as it completes. Checks that time out
// are retried once after the first pass, so a registry that is slow or
// rate-limiting for a while doesn't leave those images unchecked until the
// next sweep. Must be started via `go m.runDriftSweep(...)` — does not hold
// m.mu itself except briefly inside checkDriftOne.
func (m *MirrorManager) runDriftSweep(ctx context.Context, destinations []string, requireSignedByIS map[string]bool) {
	defer func() {
		m.mu.Lock()
		m.driftSweepRunning = false
		m.mu.Unlock()
		oclog.Println("CheckExist: background drift sweep complete")
	}()

	timedOut := m.runDriftPass(ctx, destinations, requireSignedByIS, false)
	if len(timedOut) == 0 || ctx.Err() != nil {
		return
	}
	oclog.Printf("CheckExist: %d of %d checks timed out, retrying them once\n", len(timedOut), len(destinations))
	m.runDriftPass(ctx, timedOut, requireSignedByIS, true)
}

// runDriftPass runs checkDriftAttempt for every destination, bounded to
// driftSweepConcurrency in flight, and returns the destinations whose check
// timed out and should be retried (always empty when finalAttempt is true).
func (m *MirrorManager) runDriftPass(ctx context.Context, destinations []string, requireSignedByIS map[string]bool, finalAttempt bool) []string {
	var (
		timedOutMu sync.Mutex
		timedOut   []string
	)
	sem := make(chan struct{}, driftSweepConcurrency)
	var wg sync.WaitGroup
	for _, dest := range destinations {
		wg.Add(1)
		sem <- struct{}{}
		go func(dest string) {
			defer wg.Done()
			defer func() { <-sem }()
			if m.checkDriftAttempt(ctx, dest, requireSignedByIS, finalAttempt) {
				timedOutMu.Lock()
				timedOut = append(timedOut, dest)
				timedOutMu.Unlock()
			}
		}(dest)
	}
	wg.Wait()
	return timedOut
}

// checkDriftOne verifies a single destination against the target registry
// and applies the result to the shared imagestate. All network calls —
// CheckExist, the upstream digest of a tag-referenced additional image and
// the cosign signature lookup — run without m.mu; the entry is then
// re-fetched under the lock once and only updated if it is still the entry
// the checks were made for (same State, PermanentlyFailed and Source).
// Otherwise a resolve, orphan sweep or worker callback changed it in the
// meantime and the (now stale) result is dropped (#149).
func (m *MirrorManager) checkDriftOne(ctx context.Context, dest string, requireSignedByIS map[string]bool) {
	m.checkDriftAttempt(ctx, dest, requireSignedByIS, true)
}

// checkDriftAttempt is checkDriftOne for one pass of the drift sweep. When
// finalAttempt is false and the CheckExist call runs into driftCheckTimeout
// (while parentCtx is still alive), it leaves the entry untouched and returns
// true so the sweep can retry it; otherwise it applies the result exactly like
// checkDriftOne and returns false.
func (m *MirrorManager) checkDriftAttempt(parentCtx context.Context, dest string, requireSignedByIS map[string]bool, finalAttempt bool) (retryLater bool) {
	ctx, cancel := context.WithTimeout(parentCtx, driftCheckTimeout)
	defer cancel()

	m.mu.Lock()
	entry, ok := m.imageState[dest]
	if !ok || entry == nil || len(m.owners[dest]) == 0 {
		m.mu.Unlock()
		return false
	}
	permanentlyFailedRecoveryCheck := entry.State == stateFailed && entry.PermanentlyFailed
	if entry.State != stateMirrored && !permanentlyFailedRecoveryCheck {
		// Spec narrowing, a fresh resolve, or a worker callback already
		// changed this entry since the sweep snapshot was taken — it's no
		// longer in a state this sweep is responsible for.
		m.mu.Unlock()
		return false
	}
	snap := *entry
	checkSignature := needsSignatureCheck(dest, entry, m.owners[dest], requireSignedByIS)
	m.mu.Unlock()

	exists, checkErr := m.checkExistNoLock(ctx, dest)
	if retryTimedOutCheck(ctx, parentCtx, finalAttempt, checkErr) {
		return true
	}

	var (
		sourceDigest  string
		haveDigest    bool
		sigErr        error
		haveSignature bool
		upstreamMoved bool
	)
	if !permanentlyFailedRecoveryCheck && checkErr == nil && exists {
		sourceDigest, haveDigest = m.sourceDigestNoLock(ctx, snap.Origin, snap.Source)
		upstreamMoved = haveDigest && snap.SourceDigest != "" && snap.SourceDigest != sourceDigest
	}
	if checkErr == nil && exists && !upstreamMoved && checkSignature {
		haveSignature, sigErr = m.signatureErrNoLock(ctx, dest)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok = m.imageState[dest]
	if !ok || entry == nil || entry.State != snap.State || entry.PermanentlyFailed != snap.PermanentlyFailed || entry.Source != snap.Source {
		return false
	}

	if permanentlyFailedRecoveryCheck {
		m.applyRecoveryCheckLocked(dest, entry, exists, checkErr, checkSignature, haveSignature && sigErr == nil)
		return false
	}

	if checkErr != nil {
		ocmetrics.ManagerDriftCheckErrorsTotal.WithLabelValues(m.TargetName).Inc()
		oclog.Printf("CheckExist error for %s: %v – assuming present\n", dest, checkErr)
		m.mirrored[dest] = true
		return false
	}
	if !exists {
		oclog.Printf("Image %s marked Mirrored but not found in registry; resetting to Pending\n", dest)
		entry.State = statePending
		entry.LastError = ""
		entry.RetryCount = 0
		entry.NextRetryAt = nil
		m.resetMirroredLocked(dest)
		return false
	}
	if haveDigest && m.applySourceDigestLocked(entry, sourceDigest) {
		oclog.Printf("Additional image %s: upstream source %s has moved; resetting to Pending for re-mirror\n", dest, entry.Source)
		entry.State = statePending
		entry.LastError = ""
		entry.RetryCount = 0
		entry.NextRetryAt = nil
		m.resetMirroredLocked(dest)
		return false
	}
	m.mirrored[dest] = true
	if haveSignature && !entry.SignatureVerified {
		m.applySignatureResultLocked(dest, entry, sigErr)
	}
	return false
}

// applyRecoveryCheckLocked applies the drift check of a permanently failed
// image. checkSignature says whether it must be signed, signed whether a valid
// signature was found. Caller must hold m.mu.
func (m *MirrorManager) applyRecoveryCheckLocked(dest string, entry *imagestate.ImageEntry, exists bool, checkErr error, checkSignature, signed bool) {
	// During CheckExist windows, verify the target registry. If not
	// found, reset for a fresh retry cycle (handles transient upstream
	// unavailability). PermanentlyFailed stays true so the
	// catalog-build gate remains open.
	if checkErr != nil {
		ocmetrics.ManagerDriftCheckErrorsTotal.WithLabelValues(m.TargetName).Inc()
		oclog.Printf("CheckExist error for permanently-failed image %s: %v – keeping Failed\n", dest, checkErr)
		return
	}
	switch {
	case exists && checkSignature && !signed:
		// Present but not (verifiably) signed: its presence alone must
		// not turn it back into a usable image.
		oclog.Printf("Permanently-failed image %s found in target, but its signature is not verified – keeping Failed\n", dest)
	case exists:
		oclog.Printf("Permanently-failed image %s found in target; marking Mirrored\n", dest)
		m.mirrored[dest] = true
		entry.State = stateMirrored
		entry.LastError = ""
		entry.SignatureVerified = entry.SignatureVerified || checkSignature
		m.stateDirty = true
	default:
		oclog.Printf("Permanently-failed image %s not in target; resetting for retry\n", dest)
		entry.State = statePending
		entry.RetryCount = 0 // fresh retry window; PermanentlyFailed stays true
		entry.NextRetryAt = nil
		m.resetMirroredLocked(dest)
	}
}

// retryTimedOutCheck reports whether a non-final drift check should be
// retried: checkErr came from the per-check deadline (driftCheckTimeout on
// ctx) running out while the sweep's own parentCtx is still alive, i.e. the
// check was inconclusive rather than answered.
func retryTimedOutCheck(ctx, parentCtx context.Context, finalAttempt bool, checkErr error) bool {
	return !finalAttempt && checkErr != nil &&
		errors.Is(ctx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil
}

// resetMirroredLocked finishes moving dest out of the Mirrored state after
// its entry.State has been changed: it clears the m.mirrored fast-path flag —
// otherwise reconcile()'s Phase D "defensive sync" would flip the entry
// straight back to Mirrored on the next tick without ever dispatching a
// worker — and marks state and status dirty. Caller must hold m.mu.
func (m *MirrorManager) resetMirroredLocked(dest string) {
	delete(m.mirrored, dest)
	m.stateDirty = true
	m.statusDirty = true
}

// sourceDigestNoLock resolves the current upstream manifest digest of a
// tag-referenced additional image (imagestate.OriginAdditional) for the drift
// check, which compares it against entry.SourceDigest — the digest the worker
// resolved and reported at mirror time (see handleStatusUpdate) — in
// applySourceDigestLocked. ok is false when the check does not apply or the
// digest could not be resolved.
//
// This only applies to additional images: release and operator destinations
// are content-addressed (mirror.ComponentDestination bakes the source digest
// into the destination path), so a changed upstream digest naturally produces
// a new destination and a fresh Pending entry — the existing orphan-cleanup
// path already handles the old one. Additional images mirror straight to a
// fixed, user-chosen destination (see Collector.CollectAdditional), so a
// mutable tag moving upstream is otherwise invisible: the destination never
// changes, and mergeIntoStateWithSig would keep preserving "Mirrored"
// forever. Digest-pinned sources ("@sha256:...") can't drift and are skipped.
//
// The freshly resolved digest is always recorded (even when unchanged) as the
// new baseline. A failed resolution is logged and treated as "not drifted"
// rather than forcing a spurious re-mirror; an entry that somehow has no
// baseline yet (e.g. state migrated from before this field existed) is
// likewise treated as "not drifted" on this check, since a comparison is
// meaningless without one — the freshly resolved digest recorded here
// becomes the baseline for the next window.
//
// Must be called without m.mu held.
func (m *MirrorManager) sourceDigestNoLock(ctx context.Context, origin imagestate.ImageOrigin, source string) (string, bool) {
	if origin != imagestate.OriginAdditional || strings.Contains(source, "@sha256:") {
		return "", false
	}
	checkClient, _ := m.clientCache.GetOrCreate(m.targetInsecureHosts(), m.authConfigPath)
	digest, err := checkClient.GetDigest(ctx, source)
	if err != nil {
		oclog.Printf("CheckExist: failed to resolve digest for additional image source %s: %v\n", source, err)
		return "", false
	}
	return digest, true
}

// applySourceDigestLocked records digest (from sourceDigestNoLock) as entry's
// new drift baseline and reports whether it differs from the previous one. An
// entry without a baseline yet is never reported as drifted. Caller must hold
// m.mu.
func (m *MirrorManager) applySourceDigestLocked(entry *imagestate.ImageEntry, digest string) bool {
	drifted := entry.SourceDigest != "" && entry.SourceDigest != digest
	if entry.SourceDigest != digest {
		entry.SourceDigest = digest
		m.stateDirty = true
	}
	return drifted
}

// anyOwnerRequiresSignedImages reports whether any ImageSet in owners has
// Mirror.RequireSignedImages set, per requireSignedByIS (built once per
// reconcile from the current ImageSet list).
func anyOwnerRequiresSignedImages(owners []string, requireSignedByIS map[string]bool) bool {
	return anyOwnerEnabled(owners, requireSignedByIS)
}

// needsSignatureCheck reports whether entry's signature at dest still has to
// be verified: an owner requires signed images and no check has passed yet.
//
// Helm chart archives are packaged by this operator, and the release payload
// is verified by its GPG signature, so their tags are exempt; of tag-only
// destinations only additional images and images from Helm charts are checked.
func needsSignatureCheck(dest string, entry *imagestate.ImageEntry, owners []string, requireSignedByIS map[string]bool) bool {
	if entry.SignatureVerified || !anyOwnerRequiresSignedImages(owners, requireSignedByIS) {
		return false
	}
	return destinationDigest(dest) != "" ||
		entry.Origin == imagestate.OriginAdditional || entry.Origin == imagestate.OriginHelm
}

// unverifiedLocked counts the Mirrored entries of state whose required
// signature has not been verified yet. Caller must hold m.mu.
func (m *MirrorManager) unverifiedLocked(state imagestate.ImageState) int {
	n := 0
	for dest, entry := range state {
		if entry != nil && entry.State == stateMirrored && needsSignatureCheck(dest, entry, m.owners[dest], m.requireSignedByIS) {
			n++
		}
	}
	return n
}

// ownerArchitectures returns the architectures to copy of an image owned by
// owners: the sorted union of their Mirror.Architectures, or nil (all) when
// any owner sets none — an ImageSet that wants every architecture must get
// it even if another owner narrows the same image.
func ownerArchitectures(owners []string, archByIS map[string][]string) []string {
	seen := map[string]bool{}
	for _, name := range owners {
		archs, known := archByIS[name]
		if !known {
			continue
		}
		if len(archs) == 0 {
			return nil
		}
		for _, a := range archs {
			seen[a] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// anyOwnerEnabled reports whether any ImageSet in owners is true in byIS, a
// per-ImageSet boolean setting built once per reconcile.
func anyOwnerEnabled(owners []string, byIS map[string]bool) bool {
	for _, name := range owners {
		if byIS[name] {
			return true
		}
	}
	return false
}

// destinationDigest extracts a "sha256:<hex>" digest from a mirrored
// destination reference, handling both conventions used across origins:
// digest-derived tags ("...repo:sha256-<hex>", mirror.ComponentDestination —
// release and operator images) and digest references
// ("...repo@sha256:<hex>", additional/helm images already digest-pinned at
// the source). Returns "" for tag-only destinations.
func destinationDigest(dest string) string {
	if idx := strings.Index(dest, "@sha256:"); idx >= 0 {
		return dest[idx+1:]
	}
	const tagPrefix = ":sha256-"
	if idx := strings.LastIndex(dest, tagPrefix); idx >= 0 {
		return "sha256:" + dest[idx+len(tagPrefix):]
	}
	return ""
}

// signatureErrNoLock checks whether dest carries a valid cosign signature,
// for entries whose owning ImageSet(s) have Mirror.RequireSignedImages set and
// that have not been verified yet (see needsSignatureCheck) — SignatureVerified
// then makes it a no-op on future sweeps. cosign signatures are scoped to a
// digest, so a tag-only destination is resolved to its digest first; checked
// is false when that fails, and the check is repeated later.
//
// Must be called without m.mu held.
func (m *MirrorManager) signatureErrNoLock(ctx context.Context, dest string) (checked bool, sigErr error) {
	digest := destinationDigest(dest)
	checkClient, _ := m.clientCache.GetOrCreate(m.targetInsecureHosts(), m.authConfigPath)
	if digest == "" {
		var err error
		if digest, err = checkClient.GetDigest(ctx, dest); err != nil {
			oclog.Printf("Warning: cannot resolve the digest of %s to check its signature: %v\n", dest, err)
			return false, nil
		}
	}
	return true, cosign.HasValidSignature(ctx, checkClient, dest, digest)
}

// applySignatureResultLocked applies the result of signatureErrNoLock for
// dest. On success, sets entry.SignatureVerified. On failure, fails the entry
// via the normal retry lifecycle (State: Failed, RetryCount,
// PermanentlyFailed after 10 attempts) with a descriptive lastError, and
// clears m.mirrored[dest] so the next tick's "entry.State == stateMirrored"
// fast path does not fire and silently flip the entry back to Mirrored.
// Caller must hold m.mu.
func (m *MirrorManager) applySignatureResultLocked(dest string, entry *imagestate.ImageEntry, sigErr error) {
	if sigErr == nil {
		entry.SignatureVerified = true
		m.stateDirty = true
		m.statusDirty = true
		return
	}

	oclog.Printf("Signature check failed for %s: %v\n", dest, sigErr)
	entry.State = stateFailed
	entry.LastError = imagestate.TruncateError(fmt.Sprintf("signature check failed: %v", sigErr))
	entry.SignatureVerified = false
	m.recordFailureLocked(entry)
	m.mirrored[dest] = false
	m.stateDirty = true
	m.statusDirty = true
}

func (m *MirrorManager) reconcile(ctx context.Context) error { //nolint:gocyclo
	m.touchHeartbeat()
	defer m.touchHeartbeat()

	m.cleanupFinishedWorkers(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.drainStatusQueueLocked()

	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: m.TargetName, Namespace: m.Namespace}, mt); err != nil {
		return err
	}
	m.setTargetInsecureHosts(insecureHostsFor(mt))

	imageSets := &mirrorv1alpha1.ImageSetList{}
	if err := m.Client.List(ctx, imageSets, client.InNamespace(m.Namespace)); err != nil {
		return err
	}

	// Default concurrency=1 (one worker pod at a time) to avoid Quay blob
	// upload digest-mismatch errors. Quay's storage backend can corrupt
	// concurrent uploads of the same blob to different repositories. With
	// sequential processing, regclient's anonymous blob mount
	// (POST ?mount=<digest>) finds blobs pushed by earlier images in Quay's
	// global storage, skipping the upload entirely (zero-copy).
	concurrency := mt.Spec.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	batchSize := mt.Spec.BatchSize
	if batchSize <= 0 {
		batchSize = 50
	}
	m.maxRetries = mt.Spec.MaxRetries

	// Phase A: Load partitioned state (per-ImageSet ConfigMaps + shared index)
	// once on first run or after restart. Worker callbacks update m.imageState
	// directly so we never reload from the ConfigMaps unless the cache is
	// empty (avoids overwriting RetryCount / PermanentlyFailed changes before
	// they are flushed).
	if len(m.imageState) == 0 {
		m.loadPartitionedState(ctx, mt, imageSets)
	}
	m.reconciledImageSets = slices.Clone(mt.Spec.ImageSets)

	// From here on every listed ImageSet is seen as this MirrorTarget sees
	// it: status, cache annotations and pending triggers are its own (see
	// targetViewLocked).
	for i := range imageSets.Items {
		if containsString(mt.Spec.ImageSets, imageSets.Items[i].Name) {
			imageSets.Items[i] = *m.targetViewLocked(&imageSets.Items[i])
		}
	}

	// Forget ImageSets that were removed from spec.imageSets since the state
	// was loaded, so their images stop being dispatched, drift-checked and
	// flushed. Cleanup of a removed ImageSet is the MirrorTarget
	// controller's job (reconcileRemovedImageSets), so entries losing their
	// last owner here are dropped, not staged as orphans.
	if m.dropRemovedImageSetsLocked(mt) {
		m.stateDirty = true
	}

	// Validate the MirrorTarget's path-depth policy before resolving or
	// dispatching anything. An invalid policy (e.g. registry prefix depth >=
	// maxNestedPaths) affects every ImageSet on this target.
	targetPolicy := mirror.PolicyForTarget(mt)
	if policyErr := targetPolicy.Validate(); policyErr != nil {
		reason := pathPolicyReason(policyErr)
		for _, is := range imageSets.Items {
			if !containsString(mt.Spec.ImageSets, is.Name) {
				continue
			}
			m.reportFailureLocked(ctx, mt, &is, reason, policyErr.Error())
		}
		return nil
	}

	pathPeers := pathPolicyPeers(mt, imageSets)

	// Phase B: Per-IS resolution (may unlock mutex for network I/O).
	// The resolver does cheap network probes (manifest digest + Cincinnati
	// graph) and is gated via shouldResolve() so we don't hammer upstream
	// registries on every 30 s tick.
	// Every resolve is recorded in m.unpublishedResolves until Phase G has
	// published it. A resolve that hit a transient probe/collection error on
	// at least one entry (see resolveImageSet's doc comment) is recorded as
	// not clean: Phase G does not advance ObservedGeneration /
	// LastSuccessfulPollTime for it, so shouldResolve() retries on the very
	// next tick instead of waiting up to a full pollInterval.
	invalidRules := make(map[string]bool)
	for _, is := range imageSets.Items {
		if !containsString(mt.Spec.ImageSets, is.Name) {
			continue
		}
		// Phase A projected this target's conditions into the working view.
		if ready := apimeta.FindStatusCondition(is.Status.Conditions, conditionReady); ready != nil &&
			ready.Reason == reasonInvalidBlockedImages && ready.ObservedGeneration == is.Generation {
			invalidRules[is.Name] = true
			continue
		}
		if _, err := mirror.CompileBlockedImages(is.Spec.Mirror.BlockedImages); err != nil {
			invalidRules[is.Name] = true
			m.reportFailureLocked(ctx, mt, &is, reasonInvalidBlockedImages, err.Error())
			continue
		}
		if err := mirror.ValidateStaticSpec(targetPolicy, &is.Spec); err != nil {
			invalidRules[is.Name] = true
			m.reportFailureLocked(ctx, mt, &is, pathPolicyReason(err), err.Error())
			continue
		}
		_, hasRecollect := is.Annotations[mirrorv1alpha1.RecollectAnnotation]
		if !hasRecollect {
			if prevFail, ok := m.pathPolicyFailures[is.Name]; ok && prevFail.matches(&is, mt, pathPeers, time.Now()) {
				invalidRules[is.Name] = true
				m.reportFailureLocked(ctx, mt, &is, prevFail.reason, prevFail.message)
				continue
			}
		}
		if value, forceResync := is.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; forceResync {
			if m.resetImageSetToPendingLocked(is.Name) {
				m.stateDirty = true
				oclog.Printf("Force resync requested for ImageSet %s: reset all owned images to Pending\n", is.Name)
			}
			m.setTriggerLocked(is.Name, func(t *triggerState) { t.forceResyncHandled = value })
			delete(is.Annotations, mirrorv1alpha1.ForceResyncAnnotation)
		}
		isView := m.filterByImageSetLocked(is.Name)
		registryMoved := hasForeignDestinations(isView, mt.Spec.Registry)
		depthChanged := maxNestedPathsChanged(&is, mt, isView)
		if m.awaitsSaveLocked(&is) {
			// Resolved already; only saving the result failed. Retry the
			// save (Phase F) instead of resolving upstream every tick.
			continue
		}
		if shouldResolve(&is, mt, isView) {
			isCopy := is.DeepCopy()
			isViewSnap := cloneImageState(isView)
			m.mu.Unlock()
			recollectValue, recollect := is.Annotations[mirrorv1alpha1.RecollectAnnotation]
			resolveCtx, cancelResolve := context.WithTimeout(ctx, resolveTimeout)
			resolveRes, resolveErr := m.resolveImageSetWithResult(resolveCtx, isCopy, mt, isViewSnap)
			newPerISState, resolved, hadError := resolveRes.state, resolveRes.stateChanged, resolveRes.hadError
			cancelResolve()
			m.touchHeartbeat()
			m.mu.Lock()
			if ctx.Err() != nil {
				// Shutting down: the resolve was cut short, don't let its
				// result into the state flushOnShutdown saves.
				return ctx.Err()
			}
			if resolveErr != nil {
				oclog.Printf("Warning: failed to resolve ImageSet %s: %v\n", is.Name, resolveErr)
				if destpath.IsPolicyError(resolveErr) {
					invalidRules[is.Name] = true
					reason := pathPolicyReason(resolveErr)
					if !hadError {
						m.recordPathPolicyFailureLocked(mt, &is, pathPeers, reason, resolveErr.Error())
					}
					m.reportFailureLocked(ctx, mt, &is, reason, resolveErr.Error())
				}
			} else if crossErr := m.validateCrossImageSetCollisionsLocked(mt, imageSets, &is, newPerISState); crossErr != nil {
				oclog.Printf("Warning: path collision for ImageSet %s: %v\n", is.Name, crossErr)
				invalidRules[is.Name] = true
				reason := pathPolicyReason(crossErr)
				m.recordPathPolicyFailureLocked(mt, &is, pathPeers, reason, crossErr.Error())
				m.reportFailureLocked(ctx, mt, &is, reason, crossErr.Error())
			} else {
				delete(m.pathPolicyFailures, is.Name)
				// Merge any worker callbacks that fired during the unlock window.
				newPerISState = mergeWorkerUpdates(newPerISState, m.imageState)
				m.setUnpublishedResolveLocked(is.Name, unpublishedResolve{generation: is.Generation, clean: !hadError})
				m.setResolveProblemsLocked(is.Name, resolveRes.problems)
				if !resolveRes.upgradePathSkipped {
					m.setUpgradePathStateLocked(is.Name, upgradePathState{
						hasCrossMajor: resolveRes.hasCrossMajor,
						warnings:      resolveRes.warnings,
					})
				}
				// Phase G is the only place that records a resolve
				// (ObservedGeneration, LastSuccessfulPollTime, the Ready
				// condition), and it only runs when status is dirty. Without
				// this, a resolve that did not coincide with a worker callback
				// in the same tick was never recorded: shouldResolve() kept
				// returning true, the ImageSet was re-resolved every tick, and
				// Ready kept whatever it said before, e.g. the controller's
				// "Unbound" from before the MirrorTarget referenced it (#189).
				m.statusDirty = true
				if resolved || len(isView) == 0 {
					// Returned orphans are re-derived by Phase D's zero-owner
					// sweep below (it also catches ones left over from a
					// crash between a previous tick's ownership update and
					// its flush); no need to track them here.
					// A destination whose source changed is mirrored afresh;
					// drop its fast-path flag, or Phase D would flip the
					// reset entry straight back to Mirrored (#298).
					for dest, e := range newPerISState {
						if sourceReplaced(m.imageState[dest], e) && onlyOwner(m.owners, dest, is.Name) {
							delete(m.mirrored, dest)
						}
					}
					_ = mergeResolvedIntoConsolidated(m.imageState, m.owners, newPerISState, is.Name)
					m.recordOwnerMetaLocked(is.Name, newPerISState)
					m.stateDirty = true
				}
				if (registryMoved || (depthChanged && !hadError)) && !recollect {
					// The catalog images were built under the old registry or
					// path-depth policy. A fresh honored marker (without a
					// handled recollect) makes the ImageSet controller rebuild
					// them once for this target, as soon as the new
					// destinations are mirrored.
					if registryMoved {
						oclog.Printf("Registry of MirrorTarget %s changed to %s: re-resolved ImageSet %s for the new destinations\n", mt.Name, mt.Spec.Registry, is.Name)
					} else {
						oclog.Printf("MaxNestedPaths of MirrorTarget %s changed to %d: re-resolved ImageSet %s for the new destinations\n", mt.Name, mt.Spec.MaxNestedPaths, is.Name)
					}
					honored := time.Now().UTC().Format(time.RFC3339Nano)
					m.setTriggerLocked(is.Name, func(t *triggerState) { t.recollectHonored = honored })
				}
				if recollect {
					if m.resetFailedForRecollectLocked(is.Name) {
						oclog.Printf("Recollect for ImageSet %s: reset failed images to Pending for a fresh retry cycle\n", is.Name)
						m.stateDirty = true
					}
					// Recorded as handled, plus a fresh honored marker the
					// ImageSet controller turns into exactly one catalog
					// rebuild for this target.
					honored := time.Now().UTC().Format(time.RFC3339Nano)
					m.setTriggerLocked(is.Name, func(t *triggerState) {
						t.recollectHandled = recollectValue
						t.recollectHonored = honored
					})
				}
				// Either merged just above, or equal to what's already in
				// memory — so the cache keys this resolve used now describe
				// is.Name's entries in m.imageState.
				if m.setCatalogDigestsLocked(is.Name, resolveCacheOf(isCopy.Annotations)) {
					m.stateDirty = true
				}
			}
		} else if m.shouldRetryGraph(&is, time.Now()) {
			isCopy := is.DeepCopy()
			annotations := copyMap(isCopy.Annotations)
			m.mu.Unlock()
			resolveCtx, cancelResolve := context.WithTimeout(ctx, resolveTimeout)
			built := m.resolveGraphImage(resolveCtx, isCopy, mt, annotations, false)
			cancelResolve()
			m.touchHeartbeat()
			m.mu.Lock()
			if built {
				updated := copyMap(m.catalogDigests[is.Name])
				updated[mirrorv1alpha1.GraphImageBuiltAnnotation] = annotations[mirrorv1alpha1.GraphImageBuiltAnnotation]
				if m.setCatalogDigestsLocked(is.Name, updated) {
					m.stateDirty = true
				}
			}
			m.statusDirty = true
		}
	}

	// requireSignedByIS records, per currently-relevant ImageSet, whether
	// Mirror.RequireSignedImages is set — consulted below (and by the drift
	// sweep) so a shared destination is checked if ANY owning ImageSet
	// requires it.
	requireSignedByIS := make(map[string]bool, len(imageSets.Items))
	// skipMissingArchByIS and archByIS likewise record
	// Mirror.SkipMissingArchitectures and Mirror.Architectures for the
	// per-image copy filter (see ownerArchitectures).
	skipMissingArchByIS := make(map[string]bool, len(imageSets.Items))
	archByIS := make(map[string][]string, len(imageSets.Items))
	for _, is := range imageSets.Items {
		if containsString(mt.Spec.ImageSets, is.Name) {
			requireSignedByIS[is.Name] = is.Spec.Mirror.RequireSignedImages
			skipMissingArchByIS[is.Name] = is.Spec.Mirror.SkipMissingArchitectures
			archByIS[is.Name] = is.Spec.Mirror.Architectures
		}
	}

	// Phase C: Drift check — launch a background sweep once per CheckExist
	// interval (see startDriftSweepLocked for why this runs asynchronously
	// rather than inline).
	checkExistInterval := 6 * time.Hour
	if mt.Spec.CheckExistInterval != nil && mt.Spec.CheckExistInterval.Duration >= 10*time.Minute {
		checkExistInterval = mt.Spec.CheckExistInterval.Duration
	}
	if time.Since(m.lastDriftCheck) > checkExistInterval && !m.driftSweepRunning {
		m.lastDriftCheck = time.Now()
		// Refresh the cached client to avoid auth token scope accumulation.
		// Quay's nginx proxy returns 400 when the Bearer token exceeds ~8 KB.
		_, _ = m.clientCache.RefreshClient(m.targetInsecureHosts(), m.authConfigPath)
		m.startDriftSweepLocked(ctx, requireSignedByIS)
	}
	// Between drift sweeps, check the signature of freshly mirrored images.
	m.requireSignedByIS = requireSignedByIS
	m.startSignatureChecksLocked(ctx)

	// Phase D: Process all entries — collect pending + sweep orphans. Drift
	// verification itself happens in the background (Phase C); entries are
	// trusted here and only reset to Pending once the sweep actually finds
	// them missing, at which point a later tick's pass through this loop
	// picks up the state change.
	// pendingBundleImages holds operator bundle images (as opposed to their
	// related/operand images) collected below; they're prepended to
	// pendingImages before dispatch so worker batches drain them first. OLM
	// installs/upgrades to the bundle image directly, so getting it mirrored
	// unblocks operator installation before its related images even matter,
	// and it lets the catalog-build gate (which waits on ALL operator-origin
	// images) reach completion sooner overall.
	now := time.Now()
	pendingImages := make([]BatchItem, 0, len(m.imageState))
	pendingBundleImages := make([]BatchItem, 0, len(m.imageState))
	// Mirrored images whose architecture selection changed (see
	// archreconcile.go); dispatched after all pending images.
	var reconcileImages []BatchItem
	pruneArchitectures := mt.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation] == mirrorv1alpha1.CleanupPolicyDelete
	wantArchByDest, retainArchByRepo := m.archSelectionsLocked(archByIS)
	m.pruneArchitectures, m.retainArchByRepo = pruneArchitectures, retainArchByRepo
	m.archPlanImageSets = make(map[string]planImageSet, len(mt.Spec.ImageSets))
	for _, is := range imageSets.Items {
		if containsString(mt.Spec.ImageSets, is.Name) {
			m.archPlanImageSets[is.Name] = planImageSet{UID: is.UID, Generation: is.Generation}
		}
	}
	if m.pendingOrphans == nil {
		m.pendingOrphans = make(imagestate.ImageState)
	}
	inTargetRegistry := inRegistry(mt.Spec.Registry)

	for dest, entry := range m.imageState {
		// Orphaned entry (no ImageSet references it anymore — e.g. blocked via
		// spec.mirror.blockedImages, or dropped by spec narrowing): move it out
		// of the live working set into the pending-orphans snapshot for the
		// MirrorTarget controller's cleanup Job to pick up. Retrying or
		// drift-checking it here would keep re-mirroring an image nothing
		// references, exactly what blocking is meant to prevent.
		if len(m.owners[dest]) == 0 {
			// An entry outside the target registry was left behind by a
			// change of spec.registry (#297). The cleanup Job would delete
			// it from the old registry — with the credentials of the new
			// one, and possibly while clusters still pull from there — so
			// it is dropped without being staged for cleanup.
			if mt.Spec.Registry == "" || inTargetRegistry(dest) {
				m.pendingOrphans[dest] = entry
			}
			delete(m.imageState, dest)
			delete(m.owners, dest)
			delete(m.ownerMeta, dest)
			m.stateDirty = true
			continue
		}

		if entry.State == stateMirrored {
			m.mirrored[dest] = true
			if item, ok := m.archReconcileItemLocked(dest, entry, wantArchByDest[dest],
				anyOwnerEnabled(m.owners[dest], skipMissingArchByIS), pruneArchitectures, retainArchByRepo, now); ok {
				reconcileImages = append(reconcileImages, item)
			}
			continue
		}
		if m.mirrored[dest] {
			// Defensive sync: something (e.g. a worker callback landing
			// between two ticks) already confirmed this destination but the
			// entry's own State hadn't been updated yet. No network call —
			// just reconciling two in-memory views of the same fact.
			entry.State = stateMirrored
			m.stateDirty = true
			continue
		}

		if entry.State == stateFailed {
			if entry.RetryCount < m.effectiveMaxRetries() {
				// Transient failure: retry once its backoff has passed
				// (see recordFailureLocked); until then it stays Failed
				// and does not occupy a worker slot.
				if entry.NextRetryAt != nil && now.Before(entry.NextRetryAt.Time) {
					continue
				}
				entry.State = statePending
				entry.NextRetryAt = nil
				m.stateDirty = true
			} else if !entry.PermanentlyFailed {
				// Permanently failed. Ensure the flag is persisted: it may
				// be missing from the ConfigMap if the manager restarted
				// before the dirty-flag flush ran (retryCount reached 10
				// but permanentlyFailed=true was not yet written). Recovery
				// checks against the registry for already-PermanentlyFailed
				// entries are handled by the background drift sweep.
				entry.PermanentlyFailed = true
				m.stateDirty = true
			}
			continue
		}

		if entry.State != statePending {
			continue
		}
		if m.inProgress[dest] != "" {
			continue
		}
		item := BatchItem{
			Source:                   entry.Source,
			Dest:                     dest,
			Architectures:            wantArchByDest[dest],
			SkipMissingArchitectures: anyOwnerEnabled(m.owners[dest], skipMissingArchByIS),
		}
		if entry.IsBundleImage {
			pendingBundleImages = append(pendingBundleImages, item)
		} else {
			pendingImages = append(pendingImages, item)
		}
	}

	// Bundle images first: see pendingBundleImages' doc comment above.
	if len(pendingBundleImages) > 0 {
		pendingImages = append(pendingBundleImages, pendingImages...)
	}
	// Architecture reconciles last: those images are already usable.
	pendingImages = append(pendingImages, reconcileImages...)

	// Phase E: Dispatch worker batches up to concurrency limit.
	activePods := map[string]struct{}{}
	for _, podName := range m.inProgress {
		activePods[podName] = struct{}{}
	}
	for i := 0; i < len(pendingImages) && len(activePods) < concurrency; i += batchSize {
		end := i + batchSize
		if end > len(pendingImages) {
			end = len(pendingImages)
		}
		batch := pendingImages[i:end]
		podName, startErr := m.startWorkerBatch(ctx, mt, batch)
		if startErr != nil {
			oclog.Printf("Failed to start worker batch: %v\n", startErr)
			ocmetrics.ManagerBatchesTotal.WithLabelValues(m.TargetName, "failed").Inc()
			continue
		}
		ocmetrics.ManagerBatchesTotal.WithLabelValues(m.TargetName, "success").Inc()
		for _, item := range batch {
			m.inProgress[item.Dest] = podName
		}
		activePods[podName] = struct{}{}
		ocmetrics.ManagerActiveWorkers.WithLabelValues(m.TargetName).Set(float64(len(activePods)))
		oclog.Printf("Started worker pod %s for batch of %d images\n", podName, len(batch))
	}

	// Phase F: Flush state to each owning ImageSet's own ConfigMap + the
	// shared-image index, replacing the single consolidated ConfigMap write.
	// Reports queued while m.mu was released for resolution are applied
	// first so they are part of this flush.
	m.drainStatusQueueLocked()
	if m.stateDirty {
		m.saveStateLocked(ctx, mt)
	} else if !m.summaryWritten {
		// Nothing to flush, but no summary has been written since this
		// manager started (e.g. first run after an upgrade on a target
		// whose state is settled): write it once so the controller stops
		// decoding every state ConfigMap for its totals.
		if err := m.saveSummary(ctx, mt, m.countedLocked(mt)); err != nil {
			oclog.Printf("Warning: %v\n", err)
		}
	}

	// Phase G: Update per-IS status from the live in-memory state (filtered
	// view). Guarded by statusDirty so we skip the Kubernetes API write when
	// nothing has changed since the last reconcile, reducing spurious
	// conflict retries.
	// ImageSets with a save failure or an unpublished resolve are published
	// on every tick until that is settled (a failed status write is retried
	// too); the rest only when something changed.
	for _, is := range imageSets.Items {
		if !containsString(mt.Spec.ImageSets, is.Name) {
			continue
		}
		if invalidRules[is.Name] {
			continue
		}
		_, unpublished := m.unpublishedResolves[is.Name]
		if m.statusDirty || unpublished || m.saveFailures[is.Name] != "" {
			m.publishImageSetStatusLocked(ctx, mt, &is)
		}
	}
	m.statusDirty = false

	// Phase H: Generate and save global resources (IDMS, ITMS, CatalogSource) to ConfigMap.
	if err := m.saveGlobalResources(ctx, mt, imageSets); err != nil {
		oclog.Printf("Warning: failed to save global resources: %v\n", err)
	}

	return nil
}

// saveStateLocked saves the pending orphans and the image state; on failure
// the state stays dirty and the next tick retries. Caller must hold m.mu.
func (m *MirrorManager) saveStateLocked(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) {
	// Orphans first: once the state is saved without them, the pending
	// orphans ConfigMap is the only place they are recorded.
	if err := m.savePendingOrphansLocked(ctx, mt); err != nil {
		oclog.Printf("Warning: failed to persist orphaned images, not saving the image state either: %v\n", err)
		m.failAllSavesLocked(mt, fmt.Errorf("save pending orphans: %w", err))
		return
	}
	if err := m.flushPartitionedState(ctx, mt); err != nil {
		oclog.Printf("Warning: failed to save partitioned state: %v\n", err)
		return
	}
	m.stateDirty = false
}

// flushOnShutdown saves changes made since the last flush before the manager
// exits. ctx is already cancelled. It writes nothing unless the in-memory
// state is known to be complete: not before every state ConfigMap was loaded,
// and not while a destination that lost its last owner has not been staged
// for cleanup (a reconcile interrupted before Phase D). Skipping loses no
// more than exiting without a flush: the next manager re-derives it.
func (m *MirrorManager) flushOnShutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownFlushTimeout)
	defer cancel()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.drainStatusQueueLocked()
	if !m.stateDirty || !m.stateLoaded {
		return
	}
	for dest := range m.imageState {
		if len(m.owners[dest]) == 0 {
			oclog.Println("Skipping the final state flush: the last reconcile was interrupted")
			return
		}
	}

	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: m.TargetName, Namespace: m.Namespace}, mt); err != nil {
		oclog.Printf("Warning: skipping the final state flush: %v\n", err)
		return
	}
	if !mt.DeletionTimestamp.IsZero() {
		return
	}
	// An ImageSet this manager has not reconciled yet must not get an empty
	// state ConfigMap: that would e.g. block the adoption of legacy state.
	mt.Spec.ImageSets = slices.DeleteFunc(slices.Clone(mt.Spec.ImageSets), func(name string) bool {
		return !slices.Contains(m.reconciledImageSets, name)
	})
	m.saveStateLocked(ctx, mt)
}

// awaitsSaveLocked reports whether is was cleanly resolved at its current
// generation but the result could not be saved yet. Such an ImageSet is not
// resolved again — that would hit upstream every tick while e.g. an
// oversized state keeps failing — unless a recollect asks for it. A new
// generation is resolved as usual: narrowing the ImageSet is how an
// oversized state is fixed. Caller must hold m.mu.
func (m *MirrorManager) awaitsSaveLocked(is *mirrorv1alpha1.ImageSet) bool {
	if m.saveFailures[is.Name] == "" {
		return false
	}
	if _, recollect := is.Annotations[mirrorv1alpha1.RecollectAnnotation]; recollect {
		return false
	}
	u, ok := m.unpublishedResolves[is.Name]
	return ok && u.clean && u.generation == is.Generation
}

// setUnpublishedResolveLocked records a resolve of isName for Phase G. A
// clean resolve is not replaced by a later unclean one of the same
// generation — what it resolved is still in the state. Caller must hold m.mu.
func (m *MirrorManager) setUnpublishedResolveLocked(isName string, u unpublishedResolve) {
	if m.unpublishedResolves == nil {
		m.unpublishedResolves = make(map[string]unpublishedResolve)
	}
	if prev, ok := m.unpublishedResolves[isName]; ok && prev.clean && !u.clean && prev.generation == u.generation {
		return
	}
	m.unpublishedResolves[isName] = u
}

// publishImageSetStatusLocked writes is's status entry for this target
// (Phase G). While is's state could not be saved, only the failure is
// reported; otherwise the live counts are published, together with a resolve
// not published yet. Caller must hold m.mu.
func (m *MirrorManager) publishImageSetStatusLocked(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, is *mirrorv1alpha1.ImageSet) {
	if msg := m.saveFailures[is.Name]; msg != "" {
		m.reportFailureLocked(ctx, mt, is, reasonStateSaveFailed, msg)
		return
	}
	u, resolved := m.unpublishedResolves[is.Name]
	if m.updateImageSetStatusLocked(ctx, mt, is, m.filterByImageSetLocked(is.Name), resolved && u.clean && u.generation == is.Generation) {
		delete(m.unpublishedResolves, is.Name)
	}
}

// unpublishedResolve is a resolve of an ImageSet whose result has not been
// published in its status yet.
type unpublishedResolve struct {
	// generation is the ImageSet generation that was resolved.
	generation int64
	// clean is false when an entry could not be resolved (see
	// resolveImageSet's hadError); such a resolve does not advance the
	// observed generation and is retried on the next tick.
	clean bool
}

// upgradePathState records the cross-major upgrade path evaluation for one
// ImageSet from its most recent resolve.
type upgradePathState struct {
	hasCrossMajor bool
	warnings      []string
}

// setResolveProblemsLocked records why part of isName could not be resolved,
// for its status; nil clears it. Caller must hold m.mu.
func (m *MirrorManager) setResolveProblemsLocked(isName string, problems []string) {
	if len(problems) == 0 {
		delete(m.resolveProblems, isName)
		return
	}
	if m.resolveProblems == nil {
		m.resolveProblems = make(map[string][]string)
	}
	m.resolveProblems[isName] = problems
}

// addResolveProblemsLocked adds isName's resolve problems to the reason and
// message of its Ready condition. Caller must hold m.mu.
func (m *MirrorManager) addResolveProblemsLocked(isName string, total int, reason, msg string) (string, string) {
	problems := strings.Join(m.resolveProblems[isName], "; ")
	switch {
	case problems == "":
		return reason, msg
	case total == 0:
		return reason, msg + ": " + problems
	default:
		return reasonCollectedWithWarnings, msg + "; warning: " + problems
	}
}

func (m *MirrorManager) setUpgradePathStateLocked(isName string, st upgradePathState) {
	if m.upgradePaths == nil {
		m.upgradePaths = make(map[string]upgradePathState)
	}
	m.upgradePaths[isName] = st
}

// dropRemovedImageSetsLocked removes every owner that is no longer in
// mt.Spec.ImageSets from m.owners, drops entries left without any owner and
// forgets the removed ImageSets' catalog digests. Returns true if anything
// changed. Caller must hold m.mu.
func (m *MirrorManager) dropRemovedImageSetsLocked(mt *mirrorv1alpha1.MirrorTarget) bool {
	changed := false
	for dest, names := range m.owners {
		kept := names[:0:0]
		for _, n := range names {
			if containsString(mt.Spec.ImageSets, n) {
				kept = append(kept, n)
			}
		}
		if len(kept) == len(names) {
			continue
		}
		changed = true
		if len(kept) > 0 {
			m.owners[dest] = kept
			m.pruneOwnerMetaLocked(dest)
			continue
		}
		oclog.Printf("Dropping %s: its ImageSet was removed from MirrorTarget %s\n", dest, m.TargetName)
		delete(m.owners, dest)
		delete(m.ownerMeta, dest)
		delete(m.imageState, dest)
		delete(m.mirrored, dest)
	}
	for isName := range m.catalogDigests {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.catalogDigests, isName)
		}
	}
	for isName := range m.triggers {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.triggers, isName)
		}
	}
	for isName := range m.unpublishedResolves {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.unpublishedResolves, isName)
		}
	}
	for isName := range m.saveFailures {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.saveFailures, isName)
		}
	}
	for isName := range m.resolveProblems {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.resolveProblems, isName)
		}
	}
	for isName := range m.upgradePaths {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.upgradePaths, isName)
		}
	}
	for isName := range m.pathPolicyFailures {
		if !containsString(mt.Spec.ImageSets, isName) {
			delete(m.pathPolicyFailures, isName)
		}
	}
	m.pruneGraphRetries(mt.Spec.ImageSets)
	return changed
}

// graphRetryState tracks exponential backoff for a failing Cincinnati
// graph-data image build.
type graphRetryState struct {
	failures    int
	nextRetryAt time.Time
}

func (m *MirrorManager) inGraphBackoff(isName string, now time.Time) bool {
	m.graphMu.Lock()
	defer m.graphMu.Unlock()
	st, ok := m.graphRetries[isName]
	return ok && now.Before(st.nextRetryAt)
}

func (m *MirrorManager) recordGraphFailure(isName string, now time.Time) time.Time {
	m.graphMu.Lock()
	defer m.graphMu.Unlock()
	if m.graphRetries == nil {
		m.graphRetries = make(map[string]graphRetryState)
	}
	st := m.graphRetries[isName]
	st.failures++
	st.nextRetryAt = now.Add(retryBackoff(st.failures))
	m.graphRetries[isName] = st
	return st.nextRetryAt
}

func (m *MirrorManager) clearGraphFailure(isName string) {
	m.graphMu.Lock()
	defer m.graphMu.Unlock()
	delete(m.graphRetries, isName)
}

func (m *MirrorManager) pruneGraphRetries(keep []string) {
	m.graphMu.Lock()
	defer m.graphMu.Unlock()
	for isName := range m.graphRetries {
		if !containsString(keep, isName) {
			delete(m.graphRetries, isName)
		}
	}
}

// shouldRetryGraph reports whether is needs a graph-only retry because
// platform.graph is enabled, no graph image is recorded yet, and any previous
// failure backoff has elapsed.
func (m *MirrorManager) shouldRetryGraph(is *mirrorv1alpha1.ImageSet, now time.Time) bool {
	if !is.Spec.Mirror.Platform.Graph {
		return false
	}
	if is.Annotations[mirrorv1alpha1.GraphImageBuiltAnnotation] != "" {
		return false
	}
	return !m.inGraphBackoff(is.Name, now)
}

// setImageStateLocked updates the in-memory state for a single destination
// and marks the consolidated state dirty so the next reconcile tick flushes
// the change to the ConfigMap. Caller must hold m.mu.
func (m *MirrorManager) setImageStateLocked(dest, st, lastError string) {
	entry, ok := m.imageState[dest]
	if !ok {
		return
	}
	lastError = imagestate.TruncateError(lastError)
	// Idempotency: skip if already in the desired state with the same
	// error. Prevents duplicate HTTP retries from inflating RetryCount.
	if entry.State == st && entry.LastError == lastError {
		return
	}
	entry.State = st
	entry.LastError = lastError
	if st != stateMirrored {
		m.resetMirroredLocked(dest) // also marks state and status dirty
	} else {
		m.stateDirty = true
		m.statusDirty = true
	}
	if st == stateFailed {
		m.recordFailureLocked(entry)
	} else {
		entry.NextRetryAt = nil
	}
}

// retryBackoff returns how long a failed image waits before its next
// attempt after retryCount failures: retryBackoffBase doubled per failure,
// capped at retryBackoffMax, with up to ±10% jitter so that images that
// failed together (e.g. one upstream outage) don't all retry in lockstep.
func retryBackoff(retryCount int) time.Duration {
	d := retryBackoffMax
	if retryCount >= 1 && retryCount <= 7 { // 1m << 6 = 64m already exceeds the cap
		d = min(retryBackoffBase<<(retryCount-1), retryBackoffMax)
	}
	jitter := time.Duration(mathrand.Int64N(int64(d/5))) - d/10 //nolint:gosec // jitter, not security
	return d + jitter
}

// effectiveMaxRetries returns m.maxRetries, or defaultMaxRetries when unset.
// Caller must hold m.mu.
func (m *MirrorManager) effectiveMaxRetries() int {
	if m.maxRetries > 0 {
		return m.maxRetries
	}
	return defaultMaxRetries
}

// recordFailureLocked counts one failed attempt of entry: it bumps
// RetryCount, schedules the next attempt after retryBackoff and marks the
// entry permanently failed once the retry budget is used up. Caller must
// hold m.mu.
func (m *MirrorManager) recordFailureLocked(entry *imagestate.ImageEntry) {
	entry.RetryCount++
	ocmetrics.ManagerWorkerRetriesTotal.WithLabelValues(m.TargetName).Inc()
	next := metav1.NewTime(time.Now().Add(retryBackoff(entry.RetryCount)))
	entry.NextRetryAt = &next
	if entry.RetryCount >= m.effectiveMaxRetries() && !entry.PermanentlyFailed {
		entry.PermanentlyFailed = true
	}
}

// flushPartitionedState writes m.imageState back out to each owning
// ImageSet's own ConfigMap plus the MirrorTarget's shared-image index,
// replacing the single consolidated ConfigMap write. All owners of a shared
// destination get the same values (State/RetryCount/etc. describe one
// underlying mirrored image, same as the pre-partitioning consolidated
// model) — multi-CM writes are not atomic (see
// docs/design/imagestate-per-imageset-partitioning.md §4), so a crash
// mid-flush can transiently leave one owner's copy stale; the next
// successful flush corrects it, and mergeLoadedEntry resolves any
// divergence observed on the next load.
// Caller must hold m.mu.
func (m *MirrorManager) flushPartitionedState(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) error {
	perImageSet := make(map[string]imagestate.ImageState, len(mt.Spec.ImageSets))
	for _, isName := range mt.Spec.ImageSets {
		perImageSet[isName] = make(imagestate.ImageState)
	}

	index := make(imagestate.SharedIndex)
	for dest, entry := range m.imageState {
		names := m.owners[dest]
		for _, isName := range names {
			state, ok := perImageSet[isName]
			if !ok {
				// isName was removed from mt.Spec.ImageSets: never re-create
				// its ConfigMap — the MirrorTarget controller consumes and
				// deletes it (dropRemovedImageSetsLocked normally already
				// removed such owners).
				continue
			}
			// Each owner's ConfigMap carries its own spec metadata, which
			// the controller's catalog-build gate and the next load read.
			state[dest] = m.ownerView(dest, isName, entry)
		}
		if len(names) > 1 {
			index[dest] = append([]string(nil), names...)
		}
	}

	var firstErr error
	saveFailures := make(map[string]string)
	for isName, state := range perImageSet {
		if err := imagestate.SaveWithCatalogDigests(ctx, m.Client, m.Namespace, m.TargetName, isName, state, m.catalogDigests[isName], mt, m.Scheme); err != nil {
			saveFailures[isName] = saveFailureMessage(err)
			if firstErr == nil {
				firstErr = fmt.Errorf("save state for imageset %s: %w", isName, err)
			}
		}
	}
	m.setSaveFailuresLocked(saveFailures)
	if err := imagestate.SaveIndex(ctx, m.Client, m.Namespace, m.TargetName, index, mt, m.Scheme); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("save shared image index: %w", err)
	}
	// Written last, and only when everything it summarises was saved, so the
	// controller never publishes counts ahead of the per-ImageSet state:
	// after a failed write the last saved summary stays (#296).
	if firstErr != nil {
		return firstErr
	}
	return m.saveSummary(ctx, mt, m.countedLocked(mt))
}

// failAllSavesLocked records err as the save failure of every ImageSet of
// mt, for a flush that could not even be attempted. Caller must hold m.mu.
func (m *MirrorManager) failAllSavesLocked(mt *mirrorv1alpha1.MirrorTarget, err error) {
	failures := make(map[string]string, len(mt.Spec.ImageSets))
	for _, isName := range mt.Spec.ImageSets {
		failures[isName] = saveFailureMessage(err)
	}
	m.setSaveFailuresLocked(failures)
}

// setSaveFailuresLocked replaces the recorded save failures. An ImageSet
// whose state is saved again gets its full status published on this tick.
// Caller must hold m.mu.
func (m *MirrorManager) setSaveFailuresLocked(failures map[string]string) {
	for isName := range m.saveFailures {
		if _, still := failures[isName]; !still {
			m.statusDirty = true
		}
	}
	m.saveFailures = failures
}

// savePendingOrphansLocked appends the buffered orphans to the MirrorTarget's
// pending-orphans ConfigMap and forgets them once that succeeded. Orphans
// whose destination is back in the working set (re-added to an ImageSet
// before they could be saved) are dropped first: cleanup must never delete
// an image that is needed again. Caller must hold m.mu.
func (m *MirrorManager) savePendingOrphansLocked(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) error {
	for dest := range m.pendingOrphans {
		if _, needed := m.imageState[dest]; needed {
			delete(m.pendingOrphans, dest)
		}
	}
	if len(m.pendingOrphans) == 0 {
		return nil
	}
	if err := m.appendOrphans(ctx, mt, m.pendingOrphans); err != nil {
		return err
	}
	m.pendingOrphans = make(imagestate.ImageState)
	return nil
}

// countedLocked returns every destination with at least one owner in
// mt.Spec.ImageSets, once. Caller must hold m.mu.
func (m *MirrorManager) countedLocked(mt *mirrorv1alpha1.MirrorTarget) imagestate.ImageState {
	counted := make(imagestate.ImageState, len(m.imageState))
	for dest, entry := range m.imageState {
		for _, isName := range m.owners[dest] {
			if containsString(mt.Spec.ImageSets, isName) {
				counted[dest] = entry
				break
			}
		}
	}
	return counted
}

// saveSummary writes the MirrorTarget-level summary (deduplicated counts over
// counted, which must hold each destination with an owner in
// mt.Spec.ImageSets once) for the MirrorTarget controller.
func (m *MirrorManager) saveSummary(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, counted imagestate.ImageState) error {
	summary := imagestate.Summary{ImageSets: append([]string(nil), mt.Spec.ImageSets...)}
	sort.Strings(summary.ImageSets)
	summary.Total, summary.Mirrored, summary.Pending, summary.Failed = imagestate.Counts(counted)
	if err := imagestate.SaveSummary(ctx, m.Client, m.Namespace, m.TargetName, summary, mt, m.Scheme); err != nil {
		return fmt.Errorf("save image summary: %w", err)
	}
	m.summaryWritten = true
	return nil
}

// setCatalogDigestsLocked records the catalog digests isName's entries were
// resolved from, reporting whether they changed (and so need a flush).
// Caller must hold m.mu.
func (m *MirrorManager) setCatalogDigestsLocked(isName string, digests map[string]string) bool {
	if m.catalogDigests == nil {
		m.catalogDigests = make(map[string]map[string]string)
	}
	if maps.Equal(m.catalogDigests[isName], digests) {
		return false
	}
	m.catalogDigests[isName] = digests
	return true
}

// appendOrphans merges newOrphans into the MirrorTarget's pending-orphans
// ConfigMap, which the MirrorTarget controller consumes to create a cleanup
// Job for images dropped from every ImageSet that used to need them (spec
// narrowing or blocking) — the same way it does for a fully removed
// ImageSet, just sourced here instead of inferred by scanning a consolidated
// map (there no longer is one).
// Caller must hold m.mu.
func (m *MirrorManager) appendOrphans(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, newOrphans imagestate.ImageState) error {
	cmName := imagestate.OrphansConfigMapName(m.TargetName)
	existing, err := imagestate.LoadByConfigMapName(ctx, m.Client, m.Namespace, cmName)
	if err != nil {
		return fmt.Errorf("load pending orphans: %w", err)
	}
	for dest, entry := range newOrphans {
		existing[dest] = entry
	}
	return imagestate.SaveRaw(ctx, m.Client, m.Namespace, cmName, existing, mt, m.Scheme)
}

func (m *MirrorManager) saveGlobalResources(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, imageSets *mirrorv1alpha1.ImageSetList) error {
	idms, err := resources.GenerateIDMS(m.TargetName, m.imageState)
	if err != nil {
		return fmt.Errorf("generate IDMS: %w", err)
	}

	itms, err := resources.GenerateITMS(m.TargetName, m.imageState)
	if err != nil {
		return fmt.Errorf("generate ITMS: %w", err)
	}

	data := map[string]string{
		"idms.yaml": string(idms),
		"itms.yaml": string(itms),
	}

	// Index the Operator spec for every catalog referenced by this
	// MirrorTarget's ImageSets, keyed by source catalog reference, so the
	// CatalogSource/ClusterCatalog target image can be computed with the
	// exact same TargetCatalog/TargetTag overrides the catalog-builder Job
	// used to push it (see internal/controller reconcileCatalogBuildJobs).
	opsBySource := make(map[string]mirrorv1alpha1.Operator)
	for _, is := range imageSets.Items {
		if !containsString(mt.Spec.ImageSets, is.Name) {
			continue
		}
		for _, op := range is.Spec.Mirror.Operators {
			if op.Catalog == "" {
				continue
			}
			opsBySource[op.Catalog] = op
		}
	}

	// Generate CatalogSources for all unique source catalogs in the state —
	// from each entry and from each owner's own metadata, since a shared
	// destination may have been resolved from different catalogs by its
	// owners (see specMeta).
	sourceCatalogs := make(map[string]struct{})
	addCatalog := func(origin imagestate.ImageOrigin, catalog, originRef string) {
		if origin != imagestate.OriginOperator {
			return
		}
		if catalog == "" {
			catalog = imagestate.CatalogFromOriginRef(originRef)
		}
		if catalog != "" {
			sourceCatalogs[catalog] = struct{}{}
		}
	}
	for dest, entry := range m.imageState {
		addCatalog(entry.Origin, entry.Catalog, entry.OriginRef)
		for _, meta := range m.ownerMeta[dest] {
			addCatalog(meta.Origin, meta.Catalog, meta.OriginRef)
		}
	}
	policy := mirror.PolicyForTarget(mt)
	catalogs := make(map[string]resources.CatalogInfo)
	for catSource := range sourceCatalogs {
		slug := resources.CatalogSlug(catSource)
		if _, ok := catalogs[slug]; ok {
			continue
		}
		// Fall back to a synthetic Operator{Catalog: catSource} when the
		// owning ImageSet's spec is no longer available (e.g. removed after
		// this state entry was recorded) — still correct for the common case
		// (no TargetCatalog/TargetTag).
		op, ok := opsBySource[catSource]
		if !ok {
			op = mirrorv1alpha1.Operator{Catalog: catSource}
		}
		targetImg, _, err := resources.CatalogTargetImageWithPolicy(policy, op)
		if err != nil {
			oclog.Printf("Warning: skipping CatalogSource for %s: %v\n", slug, err)
			continue
		}
		catalogs[slug] = resources.CatalogInfo{
			Options:       op.CatalogSource,
			SourceCatalog: catSource,
			TargetImage:   targetImg,
			DisplayName:   slug,
		}
	}

	for slug, cat := range catalogs {
		cs, err := resources.GenerateCatalogSource(m.TargetName+"-"+slug, m.Namespace, cat, mt.Spec.AuthSecret)
		if err != nil {
			oclog.Printf("Warning: failed to generate CatalogSource for %s: %v\n", slug, err)
			continue
		}
		data[fmt.Sprintf("catalogsource-%s.yaml", slug)] = string(cs)

		cc, err := resources.GenerateClusterCatalog(m.TargetName+"-"+slug, cat)
		if err != nil {
			oclog.Printf("Warning: failed to generate ClusterCatalog for %s: %v\n", slug, err)
			continue
		}
		data[fmt.Sprintf("clustercatalog-%s.yaml", slug)] = string(cc)
	}

	// Generate UpdateService when platform.graph is enabled on any referenced
	// ImageSet and the graph-data image has been built for this target.
	updateServiceYAML, updateServiceDiag := m.renderUpdateServiceLocked(mt, imageSets)
	if updateServiceYAML != "" {
		data[resources.UpdateServiceResourceKey] = updateServiceYAML
	}

	if indexJSON, ok := buildResourcesIndexJSON(data, updateServiceDiag); ok {
		data["index.json"] = indexJSON
	}

	cmName := fmt.Sprintf("oc-mirror-%s-resources", m.TargetName)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: m.Namespace,
			Labels: map[string]string{
				"oc-mirror.openshift.io/resource-config": m.TargetName,
			},
		},
		Data: data,
	}
	if updateServiceDiag != "" {
		cm.Annotations = map[string]string{
			resources.UpdateServiceDiagnosticAnnotation: updateServiceDiag,
		}
	}

	if err := controllerutil.SetControllerReference(mt, cm, m.Scheme); err != nil {
		oclog.Printf("Warning: failed to set owner on resources ConfigMap: %v\n", err)
	}

	existing := &corev1.ConfigMap{}
	err = m.Client.Get(ctx, client.ObjectKey{Name: cmName, Namespace: m.Namespace}, existing)
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		return m.Client.Create(ctx, cm)
	}

	existing.Data = cm.Data
	existing.Labels = cm.Labels
	setUpdateServiceDiagnosticAnnotation(existing, updateServiceDiag)
	return m.Client.Update(ctx, existing)
}

// renderUpdateServiceLocked computes the UpdateService manifest (or a
// diagnostic explaining why it was omitted) for mt when any referenced
// ImageSet has platform.graph enabled. Returns ("", "") when graph is
// disabled. Caller must hold m.mu.
func (m *MirrorManager) renderUpdateServiceLocked(mt *mirrorv1alpha1.MirrorTarget, imageSets *mirrorv1alpha1.ImageSetList) (manifestYAML, diagnostic string) {
	graphEnabled := false
	graphBuilt := false
	for i := range imageSets.Items {
		is := &imageSets.Items[i]
		if !containsString(mt.Spec.ImageSets, is.Name) || !is.Spec.Mirror.Platform.Graph {
			continue
		}
		graphEnabled = true
		if m.hasBuiltGraphImageLocked(is) {
			graphBuilt = true
		}
	}
	if !graphEnabled {
		return "", ""
	}
	if !graphBuilt {
		diag := "cannot generate UpdateService: graph-data image has not been built for this target yet"
		oclog.Printf("Warning: UpdateService not generated for target %s: %s\n", m.TargetName, diag)
		return "", diag
	}
	graphTarget, _, graphErr := graph.TargetImageWithPolicy(mirror.PolicyForTarget(mt))
	if graphErr != nil {
		oclog.Printf("Warning: UpdateService not generated for target %s: %v\n", m.TargetName, graphErr)
		return "", graphErr.Error()
	}
	us, err := resources.GenerateUpdateServiceFromState(
		resources.DefaultUpdateServiceName,
		graphTarget,
		m.imageState,
	)
	if err != nil {
		oclog.Printf("Warning: UpdateService not generated for target %s: %v\n", m.TargetName, err)
		return "", err.Error()
	}
	return string(us), ""
}

func buildResourcesIndexJSON(data map[string]string, updateServiceDiag string) (string, bool) {
	type resourceIndex struct {
		Resources   []string          `json:"resources"`
		Diagnostics map[string]string `json:"diagnostics,omitempty"`
	}
	index := resourceIndex{
		Resources: []string{"idms.yaml", "itms.yaml"},
	}
	if _, ok := data[resources.UpdateServiceResourceKey]; ok {
		index.Resources = append(index.Resources, resources.UpdateServiceResourceKey)
	}
	for key := range data {
		if strings.HasPrefix(key, "catalogsource-") || strings.HasPrefix(key, "clustercatalog-") {
			index.Resources = append(index.Resources, key)
		}
	}
	sort.Strings(index.Resources)
	if updateServiceDiag != "" {
		index.Diagnostics = map[string]string{
			resources.UpdateServiceResourceKey: updateServiceDiag,
		}
	}
	indexData, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return "", false
	}
	return string(indexData), true
}

func setUpdateServiceDiagnosticAnnotation(cm *corev1.ConfigMap, diagnostic string) {
	if diagnostic != "" {
		if cm.Annotations == nil {
			cm.Annotations = make(map[string]string)
		}
		cm.Annotations[resources.UpdateServiceDiagnosticAnnotation] = diagnostic
	} else if cm.Annotations != nil {
		delete(cm.Annotations, resources.UpdateServiceDiagnosticAnnotation)
	}
}

// hasBuiltGraphImageLocked reports whether the Cincinnati graph-data image has
// been built for is on this MirrorTarget. Checks this target's per-ImageSet
// resolve cache first, falling back to legacy annotations on the ImageSet.
// Caller must hold m.mu.
func (m *MirrorManager) hasBuiltGraphImageLocked(is *mirrorv1alpha1.ImageSet) bool {
	if m.catalogDigests[is.Name][mirrorv1alpha1.GraphImageBuiltAnnotation] != "" {
		return true
	}
	return is.Annotations[mirrorv1alpha1.GraphImageBuiltAnnotation] != ""
}

// updateImageSetStatusLocked updates the ImageSet status with aggregate counts
// filtered to entries that reference this ImageSet (isView = filterByImageSet
// result). The Ready condition is also refreshed.
//
// ObservedGeneration and LastSuccessfulPollTime are only advanced when
// justResolved is true, i.e. a resolve was attempted THIS tick and completed
// with no per-entry probe/collection errors (see the caller, manager.go
// Phase B/G, and resolveImageSet's doc comment). Status churn from worker
// callbacks does not reset the poll clock. Crucially, a resolve that hit a
// transient error and fell back to carrying over stale entries for one
// channel/catalog must NOT advance ObservedGeneration to the current
// Generation — doing so would make shouldResolve() believe this generation
// was fully handled, silently deferring a retry of the failed entry until
// the next full pollInterval (default 24h) instead of the next tick.
//
// Caller must hold m.mu.
func (m *MirrorManager) updateImageSetStatusLocked(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, is *mirrorv1alpha1.ImageSet, isView imagestate.ImageState, justResolved bool) bool {
	total, mirrored, pending, failed := imagestate.Counts(isView)
	// A copied image whose required signature is still unchecked is not done.
	unverified := m.unverifiedLocked(isView)
	mirrored, pending = mirrored-unverified, pending+unverified
	trig := m.triggers[is.Name]
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestIS := &mirrorv1alpha1.ImageSet{}
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(is), latestIS); err != nil {
			return err
		}

		if latestIS.Generation != is.Generation || latestIS.UID != is.UID {
			return fmt.Errorf("ImageSet changed while publishing generation %d", is.Generation)
		}
		// Only this MirrorTarget's own entry is written: other targets
		// mirroring the same ImageSet own theirs, and the ImageSet
		// controller derives the top-level summary from all of them.
		ts := latestIS.Status.EnsureTargetStatus(mt.Name)
		ts.Registry = mt.Spec.Registry
		ts.TotalImages = total
		ts.MirroredImages = mirrored
		ts.PendingImages = pending
		ts.FailedImages = failed
		if latestIS.Spec.Mirror.Platform.Graph {
			status := metav1.ConditionFalse
			reason, message := "GraphPending", "Waiting for the graph-data image in this target"
			if m.catalogDigests[is.Name][mirrorv1alpha1.GraphImageBuiltAnnotation] != "" {
				status, reason, message = metav1.ConditionTrue, "GraphPublished", "Graph-data image published to this target"
			}
			apimeta.SetStatusCondition(&ts.Conditions, metav1.Condition{Type: mirrorv1alpha1.ConditionTypeGraphReady, Status: status, Reason: reason, Message: message, ObservedGeneration: is.Generation})
		} else {
			apimeta.RemoveStatusCondition(&ts.Conditions, mirrorv1alpha1.ConditionTypeGraphReady)
		}
		if justResolved {
			ts.ObservedGeneration = latestIS.Generation
			now := metav1.Now()
			ts.LastSuccessfulPollTime = &now
		}
		// Handled values are only written while the annotation is still
		// set; the ImageSet controller clears them once it removed it.
		if v, ok := latestIS.Annotations[mirrorv1alpha1.RecollectAnnotation]; ok && v == trig.recollectHandled {
			ts.RecollectHandled = trig.recollectHandled
		}
		if v, ok := latestIS.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; ok && v == trig.forceResyncHandled {
			ts.ForceResyncHandled = trig.forceResyncHandled
		}
		if trig.recollectHonored != "" {
			ts.RecollectHonored = trig.recollectHonored
		}

		details := make([]mirrorv1alpha1.FailedImageDetail, 0)
		for dest, entry := range isView {
			if entry == nil || !entry.PermanentlyFailed || entry.State == stateMirrored {
				continue
			}
			details = append(details, mirrorv1alpha1.FailedImageDetail{
				Source:      entry.Source,
				Destination: dest,
				Error:       entry.LastError,
				Origin:      entry.OriginRef,
			})
		}
		sort.Slice(details, func(i, j int) bool { return details[i].Destination < details[j].Destination })
		totalFailed := len(details)
		if totalFailed > maxFailedImageDetails {
			details = details[:maxFailedImageDetails]
		}
		ts.FailedImageDetails = details

		readyStatus := metav1.ConditionTrue
		readyReason := "Collected"
		readyMsg := fmt.Sprintf("Collected %d images (%d mirrored, %d pending, %d failed)", total, mirrored, pending, failed)
		if totalFailed > maxFailedImageDetails {
			readyMsg += fmt.Sprintf(" — showing %d of %d permanently failed images", maxFailedImageDetails, totalFailed)
		}
		// Carry the verbatim error text of the first failed image so the
		// symptom keywords from the troubleshooting doc ('unauthorized',
		// 'i/o timeout', 'signature verification', …) are visible directly
		// in `kubectl get imageset` — no log digging needed for triage.
		if totalFailed > 0 && details[0].Error != "" {
			readyMsg += fmt.Sprintf("; first failure: %s", details[0].Error)
		}
		if total == 0 {
			readyStatus = metav1.ConditionFalse
			readyReason = mirrorv1alpha1.ReasonEmpty
			readyMsg = "no images resolved yet"
		}
		readyReason, readyMsg = m.addResolveProblemsLocked(is.Name, total, readyReason, readyMsg)
		var activeWarnings string
		if upState, hasUpState := m.upgradePaths[is.Name]; hasUpState {
			if len(upState.warnings) > 0 {
				activeWarnings = strings.Join(upState.warnings, "; ")
				setNamedCondition(&ts.Conditions, conditionUpgradePathReady, metav1.ConditionFalse, reasonNoUpgradePath, activeWarnings, latestIS.Generation)
			} else if upState.hasCrossMajor {
				setNamedCondition(&ts.Conditions, conditionUpgradePathReady, metav1.ConditionTrue, reasonUpgradePathResolved, "All configured cross-major upgrade paths resolved", latestIS.Generation)
			} else {
				apimeta.RemoveStatusCondition(&ts.Conditions, conditionUpgradePathReady)
			}
		} else if existing := apimeta.FindStatusCondition(ts.Conditions, conditionUpgradePathReady); existing != nil && existing.Status == metav1.ConditionFalse {
			activeWarnings = existing.Message
		}
		if activeWarnings != "" && total > 0 {
			readyReason = reasonCollectedWithWarnings
			readyMsg += "; warning: " + activeWarnings
		}
		setReadyCondition(&ts.Conditions, readyStatus, readyReason, readyMsg, latestIS.Generation)

		// Update the passed-in view as well so that the caller sees the changes.
		is.Status.TotalImages, is.Status.MirroredImages = total, mirrored
		is.Status.PendingImages, is.Status.FailedImages = pending, failed
		is.Status.ObservedGeneration = ts.ObservedGeneration
		is.Status.LastSuccessfulPollTime = ts.LastSuccessfulPollTime
		is.Status.FailedImageDetails = ts.FailedImageDetails
		is.Status.Conditions = ts.Conditions
		is.Status.Targets = nil

		return m.Client.Status().Update(ctx, latestIS)
	})
	if err != nil {
		oclog.Printf("Failed to update ImageSet %s status after retries: %v\n", is.Name, err)
		return false
	}
	return true
}

// reasonStateSaveFailed is the Ready reason of a target whose image state
// could not be saved.
const reasonInvalidBlockedImages = "InvalidBlockedImages"

const reasonStateSaveFailed = "StateSaveFailed"

// reportFailureLocked sets Ready=False on this target's
// status entry of is and leaves everything else — counts, observed
// generation, poll time, handled triggers — at what was published from saved
// state. Publishing them now would report progress (or let the ImageSet
// controller remove a trigger) that a restart would lose. Caller must hold
// m.mu.
func (m *MirrorManager) reportFailureLocked(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, is *mirrorv1alpha1.ImageSet, reason, msg string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestIS := &mirrorv1alpha1.ImageSet{}
		if err := m.Client.Get(ctx, client.ObjectKeyFromObject(is), latestIS); err != nil {
			return err
		}
		if latestIS.Generation != is.Generation || latestIS.UID != is.UID {
			return nil
		}
		ts := latestIS.Status.EnsureTargetStatus(mt.Name)
		if ready := apimeta.FindStatusCondition(ts.Conditions, conditionReady); ready != nil &&
			ready.Status == metav1.ConditionFalse && ready.Reason == reason && ready.Message == msg && ready.ObservedGeneration == is.Generation {
			return nil // reported already; no write on every tick
		}
		setReadyCondition(&ts.Conditions, metav1.ConditionFalse, reason, msg, latestIS.Generation)
		return m.Client.Status().Update(ctx, latestIS)
	})
	if err != nil {
		oclog.Printf("Failed to report Ready condition on ImageSet %s: %v\n", is.Name, err)
	}
}

// saveFailureMessage is the Ready message for a state that could not be
// saved because of err.
func saveFailureMessage(err error) string {
	msg := "the image state could not be saved, the counts show the last saved state: " + err.Error()
	if errors.Is(err, imagestate.ErrStateTooLarge) {
		msg += "; split the ImageSet into several smaller ones or narrow its content"
	}
	return msg
}

// setReadyCondition manages a "Ready" condition on the ImageSet. Local helper
// to avoid importing the controller package.
func setReadyCondition(conditions *[]metav1.Condition, status metav1.ConditionStatus, reason, message string, gen int64) {
	setNamedCondition(conditions, conditionReady, status, reason, message, gen)
}

func setNamedCondition(conditions *[]metav1.Condition, condType string, status metav1.ConditionStatus, reason, message string, gen int64) {
	if conditions == nil {
		return
	}
	for i, c := range *conditions {
		if c.Type != condType {
			continue
		}
		if c.Status != status || c.Reason != reason || c.Message != message || c.ObservedGeneration != gen {
			(*conditions)[i].Status = status
			(*conditions)[i].Reason = reason
			(*conditions)[i].Message = message
			(*conditions)[i].ObservedGeneration = gen
			(*conditions)[i].LastTransitionTime = metav1.Now()
		}
		return
	}
	*conditions = append(*conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: gen,
		LastTransitionTime: metav1.Now(),
	})
}

func (m *MirrorManager) startWorkerBatch(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, items []BatchItem) (string, error) {
	batchJSON, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("failed to encode batch: %w", err)
	}

	// Annotation stores just the destination refs for pod-recovery on manager restart.
	dests := make([]string, len(items))
	for i, item := range items {
		dests[i] = item.Dest
	}
	destsJSON, _ := json.Marshal(dests)

	managerHost := fmt.Sprintf("%s-manager.%s.svc.cluster.local", m.TargetName, m.Namespace)

	envVars := []corev1.EnvVar{
		{
			Name:  "MANAGER_URL",
			Value: fmt.Sprintf("http://%s:8080", managerHost),
		},
		{
			Name: "WORKER_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: m.workerTokenSecretName(),
					},
					Key: "token",
				},
			},
		},
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		{
			Name:  "MIRROR_BATCH",
			Value: string(batchJSON),
		},
	}

	var containerArgs []string
	if mt.Spec.Insecure {
		containerArgs = append(containerArgs, "--insecure")
	}

	var volumeMounts []corev1.VolumeMount
	var volumes []corev1.Volume

	// Blob buffer volume for large image layers.  By default an emptyDir is
	// used.  When WorkerStorage is configured with a StorageClassName, a
	// generic ephemeral PVC is used instead.  Otherwise, emptyDir with the
	// configured size is used.
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "blob-buffer",
		MountPath: "/tmp/blob-buffer",
	})

	blobBufferSize := resource.MustParse("10Gi")
	if ws := mt.Spec.WorkerStorage; ws != nil && !ws.Size.IsZero() {
		blobBufferSize = ws.Size
	}

	if ws := mt.Spec.WorkerStorage; ws != nil && ws.StorageClassName != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "blob-buffer",
			VolumeSource: corev1.VolumeSource{
				Ephemeral: &corev1.EphemeralVolumeSource{
					VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							StorageClassName: ws.StorageClassName,
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: blobBufferSize,
								},
							},
						},
					},
				},
			},
		})
	} else {
		volumes = append(volumes, corev1.Volume{
			Name: "blob-buffer",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: &blobBufferSize,
				},
			},
		})
	}

	if mt.Spec.AuthSecret != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "DOCKER_CONFIG",
			Value: "/run/secrets/dockerconfig",
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "dockerconfig",
			MountPath: "/run/secrets/dockerconfig",
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "dockerconfig",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: mt.Spec.AuthSecret,
					Items: []corev1.KeyToPath{
						{Key: ".dockerconfigjson", Path: "config.json"},
					},
				},
			},
		})
	}

	// Inject proxy env vars when a proxy is configured.
	envVars = append(envVars, workerProxyEnvVars(mt.Spec.Proxy)...)

	// Inject CA bundle when configured.
	if mt.Spec.CABundle != nil {
		caKey := mt.Spec.CABundle.Key
		if caKey == "" {
			caKey = "ca-bundle.crt"
		}
		envVars = append(envVars, corev1.EnvVar{
			Name:  "SSL_CERT_FILE",
			Value: "/run/secrets/ca/" + caKey,
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "ca-bundle",
			MountPath: "/run/secrets/ca",
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "ca-bundle",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: mt.Spec.CABundle.ConfigMapName,
					},
					Items: []corev1.KeyToPath{
						{Key: caKey, Path: caKey},
					},
				},
			},
		})
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-worker-", mt.Name),
			Namespace:    m.Namespace,
			Labels: map[string]string{
				"app":          "oc-mirror-worker",
				"mirrortarget": m.TargetName,
			},
			Annotations: map[string]string{
				"mirror.openshift.io/destinations": string(destsJSON),
			},
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: pointerTo(false),
			RestartPolicy:                corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:        pointerTo(workerActiveDeadlineSeconds(len(items))),
			ServiceAccountName:           m.TargetName + "-worker",
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: pointerTo(true),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{
				{
					Name:  "worker",
					Image: m.Image,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: pointerTo(false),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
					},
					Args:         containerArgs,
					Env:          envVars,
					VolumeMounts: volumeMounts,
					Resources:    mt.Spec.Worker.Resources,
				},
			},
			Volumes:      volumes,
			NodeSelector: mt.Spec.Worker.NodeSelector,
			Tolerations:  mt.Spec.Worker.Tolerations,
			Affinity:     workerAffinity(),
		},
	}

	// Only reference a pull secret that exists: an entry with an empty name
	// makes the kubelet warn for every worker pod and is rejected by some
	// admission policies.
	if mt.Spec.AuthSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: mt.Spec.AuthSecret}}
	}

	if err := controllerutil.SetControllerReference(mt, pod, m.Scheme); err != nil {
		return "", fmt.Errorf("failed to set owner reference: %w", err)
	}

	created, err := m.Clientset.CoreV1().Pods(m.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return created.Name, nil
}

// workerAffinity asks the scheduler to spread worker pods across nodes
// instead of packing them onto one: each worker prefers nodes that do not yet
// run another worker pod in the same namespace. The rule is preferred, not
// required, so with fewer schedulable nodes than concurrent workers the pods
// still start (sharing nodes) instead of staying Pending.
func workerAffinity() *corev1.Affinity {
	return &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight: 100,
				PodAffinityTerm: corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "oc-mirror-worker"},
					},
					TopologyKey: corev1.LabelHostname,
				},
			}},
		},
	}
}

func pointerTo[T any](v T) *T {
	return &v
}

// clusterNoProxy contains address patterns that always bypass the proxy so that
// pod-to-service traffic via cluster-internal FQDNs is never routed through an
// external proxy.  Kept in sync with the controller's clusterNoProxy.
var clusterNoProxy = []string{
	"localhost",
	"127.0.0.1",
	".svc",
	".svc.cluster.local",
}

// workerProxyEnvVars returns HTTP/HTTPS/NO_PROXY environment variables (both
// upper and lower case) for the given proxy configuration so that tools that
// only check one variant still see the proxy.  Returns nil when cfg is nil.
// When a proxy is configured, clusterNoProxy entries are automatically prepended
// to NO_PROXY, and KUBERNETES_SERVICE_HOST is overridden to the FQDN so that
// client-go's in-cluster config bypasses the proxy.
func workerProxyEnvVars(cfg *mirrorv1alpha1.ProxyConfig) []corev1.EnvVar {
	if cfg == nil {
		return nil
	}
	var env []corev1.EnvVar
	if v := cfg.HTTPProxy; v != "" {
		env = append(env,
			corev1.EnvVar{Name: "HTTP_PROXY", Value: v},
			corev1.EnvVar{Name: "http_proxy", Value: v},
		)
	}
	if v := cfg.HTTPSProxy; v != "" {
		env = append(env,
			corev1.EnvVar{Name: "HTTPS_PROXY", Value: v},
			corev1.EnvVar{Name: "https_proxy", Value: v},
		)
	}
	if cfg.HTTPProxy != "" || cfg.HTTPSProxy != "" {
		noProxy := workerBuildEffectiveNoProxy(cfg.NoProxy)
		env = append(env,
			corev1.EnvVar{Name: "NO_PROXY", Value: noProxy},
			corev1.EnvVar{Name: "no_proxy", Value: noProxy},
			corev1.EnvVar{Name: "KUBERNETES_SERVICE_HOST", Value: "kubernetes.default.svc.cluster.local"},
		)
	} else if v := cfg.NoProxy; v != "" {
		env = append(env,
			corev1.EnvVar{Name: "NO_PROXY", Value: v},
			corev1.EnvVar{Name: "no_proxy", Value: v},
		)
	}
	return env
}

// workerBuildEffectiveNoProxy prepends clusterNoProxy to userNoProxy.
func workerBuildEffectiveNoProxy(userNoProxy string) string {
	base := strings.Join(clusterNoProxy, ",")
	if userNoProxy == "" {
		return base
	}
	return base + "," + userNoProxy
}

func containsString(slice []string, s string) bool {
	for _, item := range slice {
		if item == s {
			return true
		}
	}
	return false
}
