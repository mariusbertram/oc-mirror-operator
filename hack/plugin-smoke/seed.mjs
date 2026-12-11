// Real Kubernetes resources used by both local and CI browser validation.
import { createHash } from 'node:crypto';

const namespace = 'oc-mirror-demo';
// Image state lives in one ConfigMap per (MirrorTarget, ImageSet) pair;
// mirrors imagestate.ConfigMapName in pkg/mirror/imagestate.
const truncate = (name, max) => (name.length <= max ? name : name.slice(0, max).replace(/[-.]+$/, ''));
const stateConfigMapName = (mt, is) => {
  const hash = createHash('sha256').update(`${mt}\0${is}`).digest('hex').slice(0, 8);
  return `${truncate(mt, 100)}-${truncate(is, 100)}-${hash}-imagestate`;
};
const catalog = 'registry.example.com/demo/index:v1';
const slug = 'index-v1';
const metadata = (name, labels) => ({ name, namespace, ...(labels ? { labels } : {}) });
const status = {
  totalImages: 42, mirroredImages: 30, pendingImages: 10, failedImages: 2,
  imageSetStatuses: [{ name: 'demo-imageset', found: true, total: 42, mirrored: 30, pending: 10, failed: 2 }],
  conditions: [{ type: 'Ready', status: 'False', reason: 'Mirroring', message: 'Smoke fixture is mirroring', lastTransitionTime: '2026-01-01T00:00:00Z' }],
};
const exportStatus = {
  observedGeneration: 1,
  totalImages: 2,
  artifactsConfigMap: 'demo-export-artifacts',
  conditions: [{ type: 'Ready', status: 'True', reason: 'Rendered', message: 'content resolved and artifacts published', observedGeneration: 1, lastTransitionTime: '2026-01-01T00:00:00Z' }],
};
const packages = {
  catalog, targetImage: 'registry.example.com/mirror/index:v1',
  packages: [{
    name: 'demo-operator', defaultChannel: 'stable',
    channels: [
      { name: 'stable', versions: ['1.0.0', '1.1.0'] },
      { name: 'fast', versions: ['1.1.0', '1.2.0'] },
    ],
  }],
};
const resources = [
  {
    apiVersion: 'mirror.openshift.io/v1alpha1', kind: 'ImageSet', metadata: metadata('demo-imageset'),
    spec: { mirror: {
      additionalImages: [{ name: 'registry.example.com/demo/pause:latest' }],
      operators: [{ catalog, packages: [{ name: 'demo-operator' }] }],
      platform: { channels: [{ name: 'stable-4.18', type: 'ocp', minVersion: '4.18.1' }] },
    } },
  },
  {
    apiVersion: 'mirror.openshift.io/v1alpha1', kind: 'ImageSet', metadata: metadata('unbound-imageset'),
    spec: { mirror: { additionalImages: [{ name: 'registry.example.com/demo/unbound:latest' }] } },
  },
  {
    apiVersion: 'mirror.openshift.io/v1alpha1', kind: 'ImageSet', metadata: metadata('pending-imageset'),
    spec: { mirror: { additionalImages: [{ name: 'registry.example.com/demo/pending:latest' }] } },
  },
  {
    apiVersion: 'mirror.openshift.io/v1alpha1', kind: 'MirrorTarget', metadata: metadata('demo-target'),
    spec: { registry: 'registry.example.com/mirror', imageSets: ['demo-imageset', 'pending-imageset'] },
  },
  {
    apiVersion: 'v1', kind: 'ConfigMap', metadata: metadata(`oc-mirror-demo-target-${slug}-packages`, {
      'oc-mirror.openshift.io/mirrortarget': 'demo-target',
      'oc-mirror.openshift.io/catalog-packages': slug,
    }),
    data: { 'packages.json': JSON.stringify(packages) },
  },
  {
    apiVersion: 'v1', kind: 'ConfigMap', metadata: metadata(`oc-mirror-demo-target-${slug}-upstream-packages`),
    data: { 'packages.json': JSON.stringify(packages) },
  },
  {
    apiVersion: 'v1', kind: 'ConfigMap', metadata: metadata('oc-mirror-demo-target-resources'),
    data: { 'idms.yaml': 'apiVersion: config.openshift.io/v1\nkind: ImageDigestMirrorSet\nmetadata:\n  name: demo-mirrors\nspec:\n  imageDigestMirrors: []\n' },
  },
  {
    apiVersion: 'v1', kind: 'ConfigMap', metadata: metadata(stateConfigMapName('demo-target', 'demo-imageset')),
    data: { 'images.json': JSON.stringify({
      'registry.example.com/mirror/pause:latest': {
        source: 'registry.example.com/demo/pause:latest', state: 'Failed',
        retryCount: 2, lastError: 'Smoke fixture registry unavailable', origin: 'additional',
      },
    }) },
  },
  {
    apiVersion: 'mirror.openshift.io/v1alpha1', kind: 'MirrorExport', metadata: metadata('demo-export'),
    spec: {
      destination: { registry: 'registry.airgap.example.com/mirror' },
      source: { registry: 'registry.local:5000', authSecret: 'source-creds', caBundle: { configMapName: 'corp-ca', key: 'ca-bundle.crt' } },
      mirror: {
        additionalImages: [{ name: 'registry.example.com/demo/pause:latest' }],
        platform: { channels: [{ name: 'stable-4.18', type: 'ocp', minVersion: '4.18.1' }] },
      },
    },
  },
  {
    apiVersion: 'v1', kind: 'ConfigMap', metadata: metadata('demo-export-artifacts', {
      'app.kubernetes.io/managed-by': 'oc-mirror-operator',
      'mirror.openshift.io/export': 'demo-export',
    }),
    data: {
      'manifest.json': JSON.stringify({
        images: [
          { source: 'registry.example.com/demo/pause:latest', destination: 'registry.airgap.example.com/mirror/demo/pause:latest', origin: 'additional' },
        ],
      }, null, 2),
      'buildspec.json': JSON.stringify({ catalogs: [] }, null, 2),
      'idms.yaml': 'apiVersion: config.openshift.io/v1\nkind: ImageDigestMirrorSet\nmetadata:\n  name: demo-export\nspec:\n  imageDigestMirrors: []\n',
    },
  },
];
const output = process.argv.includes('--status')
  ? { status }
  : process.argv.includes('--export-status')
    ? { status: exportStatus }
    : { apiVersion: 'v1', kind: 'List', items: resources };
console.log(JSON.stringify(output));
