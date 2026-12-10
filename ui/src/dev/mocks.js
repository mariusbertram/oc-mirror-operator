/**
 * Mock data for the Console Plugin dev harness.
 * Activated via:  MOCK=true npm --prefix ui run dev
 *
 * Registers Express handlers on the webpack dev server app before the proxy
 * middleware, so no running Go backend or cluster is needed.
 */

// ── Helpers ────────────────────────────────────────────────────────────────

function json(res, data) {
  res.setHeader('Content-Type', 'application/json');
  res.end(JSON.stringify(data));
}

function yaml(res, text) {
  res.setHeader('Content-Type', 'application/yaml');
  res.end(text);
}

// ── Shared data ────────────────────────────────────────────────────────────

const TARGETS_LIST = [
  {
    namespace: 'oc-mirror-operator',
    name: 'production',
    registry: 'registry.example.com/oc-mirror',
    totalImages: 1247,
    mirroredImages: 1089,
    pendingImages: 143,
    failedImages: 15,
  },
  {
    namespace: 'oc-mirror-operator',
    name: 'staging',
    registry: 'registry.staging.example.com/oc-mirror',
    totalImages: 432,
    mirroredImages: 432,
    pendingImages: 0,
    failedImages: 0,
  },
];

const CATALOG_SLUGS = {
  production: [
    {
      slug: 'redhat-operators-v4-14',
      source: 'registry.redhat.io/redhat/redhat-operator-index:v4.14',
      targetImage: 'registry.example.com/oc-mirror/redhat/redhat-operator-index:v4.14',
      filteredPackagesUrl: '/api/v1/targets/production/catalogs/redhat-operators-v4-14/packages.json',
      upstreamPackagesUrl: '/api/v1/targets/production/catalogs/redhat-operators-v4-14/upstream-packages.json',
    },
    {
      slug: 'certified-operators-v4-14',
      source: 'registry.redhat.io/redhat/certified-operator-index:v4.14',
      targetImage: 'registry.example.com/oc-mirror/redhat/certified-operator-index:v4.14',
      filteredPackagesUrl: '/api/v1/targets/production/catalogs/certified-operators-v4-14/packages.json',
      upstreamPackagesUrl: '/api/v1/targets/production/catalogs/certified-operators-v4-14/upstream-packages.json',
    },
  ],
};

const TARGET_DETAILS = {
  production: {
    ...TARGETS_LIST[0],
    conditions: [
      { type: 'Ready', status: 'True', reason: 'ReconcileSuccess', message: 'All resources reconciled.' },
      {
        type: 'Progressing',
        status: 'True',
        reason: 'MirroringInProgress',
        message: 'Mirroring 143 pending images across 2 ImageSets.',
      },
    ],
    imageSets: [
      {
        name: 'release-4-14',
        found: true,
        total: 890,
        mirrored: 782,
        pending: 108,
        failed: 0,
        resources: [
          {
            name: 'IDMS',
            url: '/api/v1/targets/production/imagesets/release-4-14/idms.yaml',
            type: 'idms',
          },
          {
            name: 'ITMS',
            url: '/api/v1/targets/production/imagesets/release-4-14/itms.yaml',
            type: 'itms',
          },
        ],
      },
      {
        name: 'operators-stable',
        found: true,
        total: 357,
        mirrored: 307,
        pending: 35,
        failed: 15,
        resources: [
          {
            name: 'IDMS',
            url: '/api/v1/targets/production/imagesets/operators-stable/idms.yaml',
            type: 'idms',
          },
          {
            name: 'CatalogSource (redhat-operators)',
            url: '/api/v1/targets/production/imagesets/operators-stable/catalogs/redhat-operators-v4-14/catalogsource.yaml',
            type: 'catalogsource',
          },
          {
            name: 'CatalogSource (certified-operators)',
            url: '/api/v1/targets/production/imagesets/operators-stable/catalogs/certified-operators-v4-14/catalogsource.yaml',
            type: 'catalogsource',
          },
        ],
      },
    ],
    resources: [],
    catalogs: CATALOG_SLUGS.production,
  },
  staging: {
    ...TARGETS_LIST[1],
    conditions: [
      {
        type: 'Ready',
        status: 'True',
        reason: 'ReconcileSuccess',
        message: 'All 432 images mirrored successfully.',
      },
    ],
    imageSets: [
      {
        name: 'release-4-13',
        found: true,
        total: 432,
        mirrored: 432,
        pending: 0,
        failed: 0,
        resources: [
          {
            name: 'IDMS',
            url: '/api/v1/targets/staging/imagesets/release-4-13/idms.yaml',
            type: 'idms',
          },
          {
            name: 'ITMS',
            url: '/api/v1/targets/staging/imagesets/release-4-13/itms.yaml',
            type: 'itms',
          },
        ],
      },
    ],
    resources: [],
    catalogs: [],
  },
};

const IMAGE_FAILURES = {
  production: {
    failed: [
      {
        destination: 'registry.example.com/oc-mirror/openshift/release:4.14.12-x86_64-cluster-etcd-operator',
        source: 'quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123',
        state: 'Failed',
        lastError: 'dial tcp: connection refused',
        retryCount: 10,
        permanentlyFailed: true,
        imageSet: 'release-4-14',
      },
      {
        destination: 'registry.example.com/oc-mirror/openshift/release:4.14.12-x86_64-aws-ebs-csi-driver',
        source: 'quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:def456',
        state: 'Failed',
        lastError: 'unexpected EOF reading manifest',
        retryCount: 7,
        permanentlyFailed: false,
        nextRetryAt: new Date(Date.now() + 15 * 60_000).toISOString(),
        imageSet: 'release-4-14',
      },
      {
        destination: 'registry.example.com/oc-mirror/amq7/amq-broker-rhel8-operator@sha256:111aaa',
        source: 'registry.redhat.io/amq7/amq-broker-rhel8-operator@sha256:111aaa',
        state: 'Failed',
        lastError: 'unauthorized: Please login to the Red Hat Registry',
        retryCount: 10,
        permanentlyFailed: true,
        imageSet: 'operators-stable',
      },
    ],
    pending: [
      {
        destination: 'registry.example.com/oc-mirror/openshift/release:4.14.12-x86_64-machine-config-operator',
        source: 'quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:fed789',
        state: 'Pending',
        retryCount: 0,
        imageSet: 'release-4-14',
      },
      {
        destination: 'registry.example.com/oc-mirror/openshift/release:4.14.12-x86_64-kube-apiserver',
        source: 'quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc999',
        state: 'Pending',
        retryCount: 0,
        imageSet: 'release-4-14',
      },
    ],
  },
  staging: { failed: [], pending: [] },
};

// ── Catalog packages ────────────────────────────────────────────────────────

const FILTERED_PACKAGES = {
  catalog: 'redhat-operators-v4-14',
  targetImage: 'registry.example.com/oc-mirror/redhat/redhat-operator-index:v4.14',
  packages: [
    {
      name: 'amq-broker-rhel8',
      defaultChannel: 'eus-2.6.x',
      description: 'AMQ Broker is a full-featured, message-oriented middleware broker.',
      channels: [
        {
          name: 'eus-2.6.x',
          versions: ['7.11.0', '7.11.1', '7.11.2', '7.11.3'],
          entries: [
            { name: 'amq-broker-operator.v7.11.0', version: '7.11.0' },
            { name: 'amq-broker-operator.v7.11.3', version: '7.11.3' },
          ],
        },
      ],
    },
    {
      name: 'cluster-logging',
      defaultChannel: 'stable-6.0',
      description: 'The Red Hat OpenShift Logging Operator.',
      channels: [
        {
          name: 'stable-6.0',
          versions: ['6.0.0', '6.0.1', '6.0.2'],
          entries: [
            { name: 'cluster-logging.v6.0.0', version: '6.0.0' },
            { name: 'cluster-logging.v6.0.2', version: '6.0.2' },
          ],
        },
        {
          name: 'stable-5.9',
          versions: ['5.9.0', '5.9.1'],
          entries: [
            { name: 'cluster-logging.v5.9.0', version: '5.9.0' },
            { name: 'cluster-logging.v5.9.1', version: '5.9.1' },
          ],
        },
      ],
    },
  ],
};

const UPSTREAM_PACKAGES = {
  catalog: 'redhat-operators-v4-14',
  targetImage: 'registry.example.com/oc-mirror/redhat/redhat-operator-index:v4.14',
  packages: [
    ...FILTERED_PACKAGES.packages,
    {
      name: 'elasticsearch-operator',
      defaultChannel: 'eus-5.8.x',
      description: 'Elasticsearch Operator for OpenShift.',
      channels: [
        {
          name: 'eus-5.8.x',
          versions: ['5.8.0', '5.8.1', '5.8.2'],
          entries: [
            { name: 'elasticsearch-operator.v5.8.0', version: '5.8.0' },
            { name: 'elasticsearch-operator.v5.8.2', version: '5.8.2' },
          ],
        },
      ],
    },
    {
      name: 'jaeger-product',
      defaultChannel: 'stable',
      description: 'Jaeger distributed tracing system.',
      channels: [
        {
          name: 'stable',
          versions: ['1.57.0', '1.58.0'],
          entries: [
            { name: 'jaeger-operator.v1.57.0', version: '1.57.0' },
            { name: 'jaeger-operator.v1.58.0', version: '1.58.0' },
          ],
        },
      ],
    },
    {
      name: 'servicemeshoperator',
      defaultChannel: 'stable',
      description: 'Red Hat OpenShift Service Mesh Operator.',
      channels: [
        {
          name: 'stable',
          versions: ['2.5.0', '2.5.1', '2.6.0'],
          entries: [
            { name: 'servicemeshoperator.v2.5.0', version: '2.5.0' },
            { name: 'servicemeshoperator.v2.6.0', version: '2.6.0' },
          ],
        },
      ],
    },
  ],
};

const PACKAGE_CONSTRAINTS = [
  {
    name: 'amq-broker-rhel8',
    minVersion: '7.11.0',
    maxVersion: '7.11.3',
    channels: [{ name: 'eus-2.6.x' }],
    defaultChannel: 'eus-2.6.x',
  },
  {
    name: 'cluster-logging',
    defaultChannel: 'stable-6.0',
    previousVersions: 2,
  },
];

const TARGET_SPECS = {
  production: {
    registry: 'registry.example.com/oc-mirror',
    insecure: false,
    authSecret: 'registry-credentials',
    concurrency: 8,
    batchSize: 10,
    pollInterval: '24h0m0s',
    checkExistInterval: '6h0m0s',
    maxRetries: 10,
    expose: { type: 'Route', host: 'mirror.apps.example.com' },
    proxy: {
      httpProxy: 'http://mirror:xxxxx@proxy.corp.example.com:8080',
      httpsProxy: 'https://mirror:xxxxx@proxy.corp.example.com:8443',
      noProxy: '10.0.0.0/8',
      httpProxyHasCredentials: true,
      httpsProxyHasCredentials: true,
    },
    caBundle: { configMapName: 'corp-ca-bundle', key: 'ca-bundle.crt' },
    manager: {
      resources: { requests: { cpu: '100m', memory: '256Mi' }, limits: { cpu: '1', memory: '1Gi' } },
      nodeSelector: { 'node-role.kubernetes.io/infra': '' },
      tolerations: [{ key: 'node-role.kubernetes.io/infra', operator: 'Exists', effect: 'NoSchedule' }],
    },
    worker: {
      resources: { requests: { cpu: '250m', memory: '512Mi' }, limits: { cpu: '2', memory: '2Gi' } },
    },
    workerStorage: { size: '50Gi' },
    defaults: {
      defaultConcurrency: 20,
      defaultBatchSize: 10,
      defaultPollInterval: '24h',
      defaultCheckExistInterval: '6h',
      defaultMaxRetries: 10,
      defaultWorkerStorageSize: '10Gi',
      defaultWorkerStorageMode: 'emptyDir',
      defaultCABundleKey: 'ca-bundle.crt',
      effectiveExposeType: 'Route',
      routeAvailable: true,
      ingressAvailable: true,
      gatewayAPISupported: false,
      gatewayAPIReason: 'GatewayAPI HTTPRoute creation is not implemented',
      noProxyClusterDefaults: 'localhost,127.0.0.1,.svc,.svc.cluster.local',
    },
  },
};

const TARGET_CLEANUP = {
  production: {
    policy: 'Retain',
    pendingCleanup: ['old-imageset'],
    knownImageSets: ['release-4-14', 'operators-stable'],
    cleanupCondition: {
      type: 'Cleanup',
      status: 'False',
      reason: 'CleanupInProgress',
      message: 'Cleaning up images for: old-imageset',
    },
    jobs: [
      {
        name: 'cleanup-production-old-imageset-1a2b3c4d',
        entry: 'old-imageset',
        state: 'running',
        active: 1,
        succeeded: 0,
        failed: 0,
        startTime: '2026-04-01T10:00:00Z',
        consoleUrl: '/k8s/ns/oc-mirror-operator/batch~v1~Job/cleanup-production-old-imageset-1a2b3c4d',
      },
    ],
    jobsAuthorized: true,
  },
};

const IMAGESET_DATA = {
  'release-4-14': {
    releases: {
      graph: false,
      architectures: ['amd64', 'arm64'],
      channels: [{ name: 'stable-4.14', type: 'ocp', minVersion: '4.14.0', maxVersion: '4.14.12' }],
    },
    helm: { repositories: [] },
    blockedImages: { blockedImages: [] },
    additionalImages: { additionalImages: [] },
    operators: { operators: [] },
    settings: { requireSignedImages: false },
  },
  'operators-stable': {
    releases: { graph: false, architectures: [], channels: [] },
    helm: { repositories: [] },
    blockedImages: { blockedImages: [] },
    additionalImages: { additionalImages: [] },
    operators: {
      operators: [
        {
          catalog: 'registry.redhat.io/redhat/redhat-operator-index:v4.14',
          targetCatalog: 'redhat-operators',
          targetTag: 'v4.14',
          full: false,
          skipDependencies: false,
          packagesConfigured: true,
          signatureVerificationConfigured: true,
          signatureVerification: {
            publicKeySecretRef: {
              name: 'redhat-catalog-key',
              key: 'cosign.pub',
            },
          },
        },
      ],
    },
    settings: { requireSignedImages: true },
  },
};

const OCP_CHANNELS = [
  { name: 'stable-4.14', type: 'ocp', version: '4.14' },
  { name: 'eus-4.14', type: 'ocp', version: '4.14' },
  { name: 'stable-4.16', type: 'ocp', version: '4.16' },
  { name: 'eus-4.16', type: 'ocp', version: '4.16' },
  { name: 'stable-4.18', type: 'ocp', version: '4.18' },
  { name: 'eus-4.18', type: 'ocp', version: '4.18' },
  { name: 'stable-4.19', type: 'ocp', version: '4.19' },
  { name: 'stable-4.20', type: 'ocp', version: '4.20' },
  { name: 'stable-4.21', type: 'ocp', version: '4.21' },
  { name: 'stable-4.22', type: 'ocp', version: '4.22' },
  { name: 'stable-4', type: 'okd', version: '4.22' },
];

// ── Raw YAML stubs ─────────────────────────────────────────────────────────

const IDMS_YAML = `\
apiVersion: config.openshift.io/v1
kind: ImageDigestMirrorSet
metadata:
  name: oc-mirror-production
spec:
  imageDigestMirrors:
    - mirrors:
        - registry.example.com/oc-mirror/openshift/release
      source: quay.io/openshift-release-dev/ocp-v4.0-art-dev
    - mirrors:
        - registry.example.com/oc-mirror/openshift-release-dev/ocp-release
      source: quay.io/openshift-release-dev/ocp-release
`;

const ITMS_YAML = `\
apiVersion: config.openshift.io/v1
kind: ImageTagMirrorSet
metadata:
  name: oc-mirror-production
spec:
  imageTagMirrors:
    - mirrors:
        - registry.example.com/oc-mirror/ubi9
      source: registry.access.redhat.com/ubi9
`;

const CATALOGSOURCE_YAML = `\
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: oc-mirror-redhat-operators
  namespace: openshift-marketplace
spec:
  sourceType: grpc
  image: registry.example.com/oc-mirror/redhat/redhat-operator-index:v4.14
  displayName: Red Hat Operators (mirrored)
  publisher: Red Hat
`;

// ── Register handlers ──────────────────────────────────────────────────────

/**
 * registerMockHandlers adds all mock API routes to the webpack dev server's
 * Express app.  These are inserted before the proxy middleware so they take
 * priority regardless of whether a real backend is running.
 *
 * @param {import('express').Application} app
 */
function registerMockHandlers(app) {
  console.log('[mock] Registering mock API handlers (MOCK=true)');

  app.get('/api/v1/targets', (_req, res) => json(res, TARGETS_LIST));

  const inventory = Object.values(TARGET_DETAILS).flatMap((target) =>
    target.imageSets.map((set) => ({ name: set.name, namespace: target.namespace })),
  );
  inventory.push({ namespace: 'oc-mirror-operator', name: 'unbound-demo' });
  app.get('/api/v1/imagesets', (_req, res) => {
    const rows = Object.values(TARGET_DETAILS).flatMap((target) => target.imageSets.map((set) => ({
      ...set, namespace: target.namespace, targetName: target.name,
    })));
    const unbound = inventory.filter(({ name, namespace }) =>
      !rows.some((row) => row.name === name && row.namespace === namespace),
    ).map((set) => ({
      ...set, found: true, total: 0, pending: 0, mirrored: 0, failed: 0, resources: [], catalogs: [],
    }));
    json(res, [...rows, ...unbound]);
  });

  app.patch('/api/v1/targets/:namespace/:mt/imagesets/:imageSet/detach', (req, res) => {
    const target = TARGET_DETAILS[req.params.mt];
    if (!target || target.namespace !== req.params.namespace) return res.status(404).end();
    target.imageSets = target.imageSets.filter((item) => item.name !== req.params.imageSet);
    res.status(204).end();
  });

  app.get('/api/v1/targets/:mt', (req, res) => {
    const detail = TARGET_DETAILS[req.params.mt];
    if (!detail) return res.status(404).end();
    json(res, detail);
  });

  app.get('/api/v1/targets/:namespace/:mt/spec', (req, res) => {
    const spec = TARGET_SPECS[req.params.mt];
    if (!spec) return res.status(404).end();
    json(res, spec);
  });

  app.patch('/api/v1/targets/:namespace/:mt/spec', (_req, res) => res.status(204).end());

  app.get('/api/v1/targets/:namespace/:mt/cleanup', (req, res) => {
    const cleanup = TARGET_CLEANUP[req.params.mt] ?? {
      policy: 'Retain',
      pendingCleanup: [],
      knownImageSets: [],
      jobs: [],
      jobsAuthorized: true,
    };
    json(res, cleanup);
  });

  app.patch('/api/v1/targets/:namespace/:mt/cleanup', (_req, res) => res.status(204).end());

  app.get('/api/v1/image-queue', (req, res) => {
    const scoped = Object.entries(IMAGE_FAILURES).flatMap(([target, groups]) =>
      [...groups.failed, ...groups.pending].map((row) => ({
        ...row,
        target,
        namespace: TARGET_DETAILS[target]?.namespace ?? 'oc-mirror-operator',
        queueState: row.permanentlyFailed ? 'permanent' : row.nextRetryAt ? 'retry' : 'queued',
      })))
      .filter((row) => (!req.query.target || req.query.target === row.target) &&
        (!req.query.imageSet || req.query.imageSet === row.imageSet) &&
        (!req.query.q || JSON.stringify(row).toLowerCase().includes(String(req.query.q).toLowerCase())));
    const counts = { queued: 0, retry: 0, permanent: 0 };
    for (const row of scoped) counts[row.queueState]++;
    const rows = scoped.filter((row) => !req.query.state || req.query.state === row.queueState);
    const offset = Number(req.query.offset || 0);
    json(res, {
      rows: rows.slice(offset, offset + Number(req.query.limit || 50)),
      total: rows.length,
      counts,
      unavailable: [],
    });
  });

  app.get('/api/v1/targets/:mt/image-failures', (req, res) => {
    const failures = IMAGE_FAILURES[req.params.mt] ?? { failed: [], pending: [] };
    json(res, failures);
  });

  app.get('/api/v1/releases/channels', (_req, res) => json(res, OCP_CHANNELS));

  // Catalog packages (filtered = what is already mirrored)
  app.get('/api/v1/targets/:mt/catalogs/:slug/packages.json', (_req, res) =>
    json(res, FILTERED_PACKAGES),
  );

  // Upstream packages (full catalog)
  app.get('/api/v1/targets/:mt/catalogs/:slug/upstream-packages.json', (_req, res) =>
    json(res, UPSTREAM_PACKAGES),
  );

  // Package constraints (what the ImageSet spec defines)
  app.get('/api/v1/imagesets/:namespace/:name/catalogs/:slug/packages', (_req, res) =>
    json(res, PACKAGE_CONSTRAINTS),
  );

  app.get('/api/v1/imagesets/:namespace/:name/releases', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.releases ?? { graph: false, architectures: [], channels: [] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/helm', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.helm ?? { repositories: [] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/blocked-images', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.blockedImages ?? { blockedImages: [] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/additional-images', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.additionalImages ?? { additionalImages: [] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/operators', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.operators ?? { operators: [] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/health', (_req, res) =>
    json(res, { generation: 1, conditions: [], targets: [{ name: 'demo-target', observedGeneration: 1, conditions: [], recollectPending: false, forceResyncPending: false }] }),
  );
  app.get('/api/v1/imagesets/:namespace/:name/settings', (req, res) =>
    json(res, IMAGESET_DATA[req.params.name]?.settings ?? { requireSignedImages: false }),
  );

  app.patch('/api/v1/imagesets/:namespace/:name/releases', (_req, res) => res.status(204).end());
  app.patch('/api/v1/imagesets/:namespace/:name/helm', (_req, res) => res.status(204).end());
  app.patch('/api/v1/imagesets/:namespace/:name/blocked-images', (_req, res) => res.status(204).end());
  app.patch('/api/v1/imagesets/:namespace/:name/additional-images', (_req, res) => res.status(204).end());
  app.patch('/api/v1/imagesets/:namespace/:name/operators', (_req, res) => res.status(204).end());
  app.patch('/api/v1/imagesets/:namespace/:name/settings', (_req, res) => res.status(204).end());

  // PATCH recollect — accept and respond 204
  app.patch('/api/v1/imagesets/:namespace/:name/recollect', (_req, res) =>
    res.status(204).end(),
  );
  app.patch('/api/v1/imagesets/:namespace/:name/force-resync', (_req, res) =>
    res.status(204).end(),
  );

  // PATCH catalog packages — accept and respond 204
  app.patch('/api/v1/imagesets/:namespace/:name/catalogs/:slug/packages', (_req, res) =>
    res.status(204).end(),
  );

  // DELETE imageset — accept and respond 204
  app.delete('/api/v1/imagesets/:namespace/:name', (_req, res) =>
    res.status(204).end(),
  );

  // POST create MirrorTarget / ImageSet — accept and respond 201
  app.post('/api/v1/targets', (_req, res) => {
    res.status(201);
    json(res, { namespace: 'oc-mirror-operator', name: 'new-target', registry: 'registry.example.com/mirror' });
  });
  app.post('/api/v1/imagesets', (_req, res) => {
    res.status(201);
    json(res, { namespace: 'oc-mirror-operator', name: 'new-imageset' });
  });

  // PATCH attach / detach ImageSet — accept and respond 204
  app.patch('/api/v1/targets/:namespace/:name/imagesets/:imageSet/attach', (_req, res) =>
    res.status(204).end(),
  );
  app.patch('/api/v1/targets/:namespace/:name/imagesets/:imageSet/detach', (_req, res) =>
    res.status(204).end(),
  );

  // Raw YAML resources
  app.get('/api/v1/targets/:mt/imagesets/:is/idms.yaml', (_req, res) =>
    yaml(res, IDMS_YAML),
  );
  app.get('/api/v1/targets/:mt/imagesets/:is/itms.yaml', (_req, res) =>
    yaml(res, ITMS_YAML),
  );
  app.get('/api/v1/targets/:mt/imagesets/:is/catalogs/:slug/catalogsource.yaml', (_req, res) =>
    yaml(res, CATALOGSOURCE_YAML),
  );
  app.get('/api/v1/targets/:mt/imagesets/:is/catalogs/:slug/clustercatalog.yaml', (_req, res) =>
    yaml(res, CATALOGSOURCE_YAML),
  );

  // ── MirrorExports ──────────────────────────────────────────────────────────
  const EXPORT_ARTIFACTS = {
    'airgap-4-18': {
      'manifest.json': JSON.stringify({
        images: [
          {
            source: 'quay.io/openshift-release-dev/ocp-release@sha256:1111aaaa',
            destination: 'registry.airgap.example.com/mirror/openshift-release-dev/ocp-release@sha256:1111aaaa',
            origin: 'release',
          },
          {
            source: 'registry.redhat.io/web-terminal/web-terminal-rhel8-operator@sha256:2222bbbb',
            destination: 'registry.airgap.example.com/mirror/web-terminal/web-terminal-rhel8-operator@sha256:2222bbbb',
            origin: 'operator',
            bundleRef: 'web-terminal.v1.11.0',
          },
        ],
      }, null, 2),
      'buildspec.json': JSON.stringify({
        catalogs: [
          {
            sourceCatalog: 'registry.redhat.io/redhat/redhat-operator-index:v4.18',
            targetRef: 'registry.airgap.example.com/mirror/redhat/redhat-operator-index:v4.18',
            packages: [{ name: 'web-terminal' }],
          },
        ],
        graph: { enabled: true, targetRef: 'registry.airgap.example.com/mirror/openshift/graph-image:latest' },
      }, null, 2),
      'idms.yaml': IDMS_YAML,
      'itms.yaml': ITMS_YAML,
      'catalogsource-redhat-operator-index-v4.18.yaml': CATALOGSOURCE_YAML,
    },
    'stale-demo': {
      'manifest.json': JSON.stringify({ images: [{ source: 'quay.io/org/app:v1', destination: 'registry.airgap.example.com/mirror/org/app:v1', origin: 'additional' }] }, null, 2),
      'buildspec.json': JSON.stringify({ catalogs: [] }, null, 2),
      'idms.yaml': IDMS_YAML,
    },
  };

  const EXPORTS = {
    'airgap-4-18': {
      name: 'airgap-4-18',
      namespace: 'oc-mirror-operator',
      generation: 2,
      observedGeneration: 2,
      stale: false,
      renderState: 'rendered',
      totalImages: 142,
      destinationRegistry: 'registry.airgap.example.com/mirror',
      destinationInsecure: false,
      sourceRegistry: 'registry.local:5000',
      artifactsConfigMap: 'airgap-4-18-artifacts',
      lastRenderedSignature: 'a1b2c3d4e5f60718',
      lastTransitionTime: '2026-04-01T10:15:00Z',
      conditions: [
        {
          type: 'Ready',
          status: 'True',
          reason: 'Rendered',
          message: 'content resolved and artifacts published',
          observedGeneration: 2,
          lastTransitionTime: '2026-04-01T10:15:00Z',
        },
      ],
      resourceVersion: '101',
      spec: {
        destination: { registry: 'registry.airgap.example.com/mirror', insecure: false },
        source: {
          registry: 'registry.local:5000',
          insecure: false,
          authSecret: 'registry-creds',
          caBundle: { configMapName: 'corporate-ca', key: 'ca-bundle.crt' },
        },
        mirror: {
          platform: {
            graph: true,
            architectures: ['amd64'],
            channels: [{ name: 'stable-4.18', type: 'ocp', minVersion: '4.18.1', maxVersion: '4.18.5', shortestPath: true }],
          },
          operators: [
            {
              catalog: 'registry.redhat.io/redhat/redhat-operator-index:v4.18',
              packages: [{ name: 'web-terminal' }],
            },
          ],
          additionalImages: [{ name: 'quay.io/example/helper:v1' }],
        },
      },
      artifactStatus: 'ready',
    },
    'stale-demo': {
      name: 'stale-demo',
      namespace: 'oc-mirror-operator',
      generation: 3,
      observedGeneration: 2,
      stale: true,
      renderState: 'rendering',
      totalImages: 18,
      destinationRegistry: 'registry.airgap.example.com/staging',
      artifactsConfigMap: 'stale-demo-artifacts',
      lastRenderedSignature: '9988776655443322',
      lastTransitionTime: '2026-04-01T11:00:00Z',
      conditions: [
        {
          type: 'Ready',
          status: 'False',
          reason: 'ExportBuildRunning',
          message: 'export build Job is resolving content',
          observedGeneration: 3,
          lastTransitionTime: '2026-04-01T11:00:00Z',
        },
      ],
      resourceVersion: '202',
      spec: {
        destination: { registry: 'registry.airgap.example.com/staging' },
        mirror: { additionalImages: [{ name: 'quay.io/org/app:v2' }] },
      },
      artifactStatus: 'ready',
    },
    'failed-demo': {
      name: 'failed-demo',
      namespace: 'oc-mirror-operator',
      generation: 1,
      observedGeneration: 0,
      stale: false,
      renderState: 'failed',
      totalImages: 0,
      destinationRegistry: 'registry.airgap.example.com/broken',
      artifactsConfigMap: 'failed-demo-artifacts',
      conditions: [
        {
          type: 'Ready',
          status: 'False',
          reason: 'ExportBuildFailed',
          message: 'export build Job failed; see Job/Pod logs for details',
          observedGeneration: 1,
          lastTransitionTime: '2026-04-01T11:10:00Z',
        },
      ],
      resourceVersion: '303',
      spec: {
        destination: { registry: 'registry.airgap.example.com/broken' },
        mirror: { additionalImages: [{ name: 'quay.io/nonexistent/image:missing' }] },
      },
      artifactStatus: 'failed',
      artifactError: 'export build Job failed; see Job/Pod logs for details',
    },
  };

  function buildExportArtifactsList(name) {
    const map = EXPORT_ARTIFACTS[name] || {};
    return Object.entries(map).map(([key, content]) => ({
      key,
      label: key === 'manifest.json' ? 'Resolved image manifest (manifest.json)'
        : key === 'buildspec.json' ? 'Catalog & graph build spec (buildspec.json)'
          : key === 'idms.yaml' ? 'ImageDigestMirrorSet (idms.yaml)'
            : key === 'itms.yaml' ? 'ImageTagMirrorSet (itms.yaml)' : key,
      category: key === 'manifest.json' ? 'manifest'
        : key === 'buildspec.json' ? 'buildspec'
          : key.startsWith('catalog') || key.startsWith('cluster') ? 'catalog' : 'mirror',
      mediaType: key.endsWith('.json') ? 'application/json' : 'application/yaml',
      format: key.endsWith('.json') ? 'json' : 'yaml',
      sizeBytes: content.length,
      url: `/api/v1/exports/${encodeURIComponent(name)}/artifacts/${encodeURIComponent(key)}`,
      downloadUrl: `/api/v1/exports/${encodeURIComponent(name)}/artifacts/${encodeURIComponent(key)}?download=1`,
    }));
  }

  function readJsonBody(req, cb) {
    let raw = '';
    req.on('data', (chunk) => { raw += chunk; });
    req.on('end', () => {
      try { cb(null, JSON.parse(raw || '{}')); } catch (err) { cb(err); }
    });
  }

  app.get('/api/v1/exports', (_req, res) => {
    json(res, Object.values(EXPORTS).map((exp) => ({
      name: exp.name,
      namespace: exp.namespace,
      generation: exp.generation,
      observedGeneration: exp.observedGeneration,
      stale: exp.stale,
      renderState: exp.renderState,
      totalImages: exp.totalImages,
      destinationRegistry: exp.destinationRegistry,
      destinationInsecure: exp.destinationInsecure,
      sourceRegistry: exp.sourceRegistry,
      artifactsConfigMap: exp.artifactsConfigMap,
      lastRenderedSignature: exp.lastRenderedSignature,
      lastTransitionTime: exp.lastTransitionTime,
      conditions: exp.conditions,
    })));
  });

  app.post('/api/v1/exports', (req, res) => {
    readJsonBody(req, (err, body) => {
      if (err || !body.name || !body.spec?.destination?.registry) {
        return res.status(400).end('name and spec.destination.registry are required');
      }
      if (EXPORTS[body.name]) return res.status(409).end(`MirrorExport "${body.name}" already exists`);
      const entry = {
        name: body.name,
        namespace: body.namespace || 'oc-mirror-operator',
        generation: 1,
        observedGeneration: 0,
        stale: false,
        renderState: 'pending',
        totalImages: 0,
        destinationRegistry: body.spec.destination.registry,
        destinationInsecure: Boolean(body.spec.destination.insecure),
        sourceRegistry: body.spec.source?.registry || '',
        artifactsConfigMap: `${body.name}-artifacts`,
        conditions: [],
        resourceVersion: '1',
        spec: body.spec,
        artifactStatus: 'missing',
      };
      EXPORTS[body.name] = entry;
      res.statusCode = 201;
      json(res, { ...entry, artifacts: [] });
    });
  });

  app.get('/api/v1/exports/:name', (req, res) => {
    const exp = EXPORTS[req.params.name];
    if (!exp) return res.status(404).end('MirrorExport not found');
    json(res, { ...exp, artifacts: buildExportArtifactsList(exp.name) });
  });

  app.put('/api/v1/exports/:name', (req, res) => {
    const exp = EXPORTS[req.params.name];
    if (!exp) return res.status(404).end('MirrorExport not found');
    readJsonBody(req, (err, body) => {
      if (err) return res.status(400).end('invalid JSON');
      const nextSpec = body.spec || body;
      exp.spec = nextSpec;
      exp.destinationRegistry = nextSpec.destination?.registry || exp.destinationRegistry;
      exp.sourceRegistry = nextSpec.source?.registry || '';
      exp.generation += 1;
      exp.stale = exp.observedGeneration > 0;
      exp.resourceVersion = String(Number(exp.resourceVersion || '1') + 1);
      json(res, { ...exp, artifacts: buildExportArtifactsList(exp.name) });
    });
  });

  app.delete('/api/v1/exports/:name', (req, res) => {
    if (!EXPORTS[req.params.name]) return res.status(404).end('MirrorExport not found');
    delete EXPORTS[req.params.name];
    delete EXPORT_ARTIFACTS[req.params.name];
    res.status(204).end();
  });

  app.get('/api/v1/exports/:name/artifacts/:key', (req, res) => {
    const map = EXPORT_ARTIFACTS[req.params.name];
    if (!map || !(req.params.key in map)) return res.status(404).end('artifact not found');
    res.setHeader('Content-Type', req.params.key.endsWith('.json') ? 'application/json' : 'application/yaml');
    res.end(map[req.params.key]);
  });
}

module.exports = { registerMockHandlers };
