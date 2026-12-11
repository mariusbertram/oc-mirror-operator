import type {
  AdditionalImageEntry,
  AdditionalImagesSpec,
  BlockedImagesSpec,
  CatalogPackagesResponse,
  CreateMirrorExportRequest,
  CreateImageSetPayload,
  CreateImageSetResponse,
  CreateMirrorTargetPayload,
  CreateMirrorTargetResponse,
  CleanupPolicy,
  HelmRepository,
  ImageFailuresResponse,
  ImageSetHealth,
  ImageQueuePage,
  ImageSetSettings,
  ImageSetInventoryRow,
  MirrorExportDetail,
  MirrorExportSummary,
  MirrorTargetSpecPatch,
  MirrorTargetSpecWire,
  OcpChannelEntry,
  OperatorEntry,
  OperatorsSpec,
  PackageConstraint,
  ReleaseSpec,
  TargetCleanupResponse,
  TargetDetail,
  TargetSummary,
  UpdateMirrorExportRequest,
} from './types';

// In the dashboard, fetch goes directly to /api (same origin via oauth-proxy).
// In the console plugin, consoleFetch is injected from the SDK and handles auth.
type FetchFn = (url: string, init?: RequestInit) => Promise<Response>;

let _fetch: FetchFn = (url, init) => fetch(url, init);
let _baseUrl = '';

export function setFetchImpl(fn: FetchFn) {
  _fetch = fn;
}

// setApiBaseUrl sets a prefix prepended to every API path.
// Plugin pages set this to the ConsolePlugin proxy path so that requests
// reach the backend via the OpenShift Console proxy mechanism.
export function setApiBaseUrl(baseUrl: string) {
  _baseUrl = baseUrl;
}

export function getApiUrl(path: string): string {
  return _baseUrl + path;
}

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

async function get<T>(path: string): Promise<T> {
  console.log('API GET:', _baseUrl + path);
  const resp = await _fetch(_baseUrl + path);
  if (!resp.ok) {
    const body = (await resp.text().catch(() => '')).trim();
    console.error('API GET failed:', _baseUrl + path, resp.status, resp.statusText, body);
    throw new ApiError(resp.status, body ? `${resp.status} ${resp.statusText}: ${body}` : `${resp.status} ${resp.statusText}: ${path}`);
  }
  const text = await resp.text();
  if (!text) return {} as T;
  return JSON.parse(text) as T;
}

async function mutate<T>(method: 'POST' | 'PUT' | 'PATCH', path: string, body: unknown): Promise<T> {
  console.log(`API ${method}:`, _baseUrl + path);
  const resp = await _fetch(_baseUrl + path, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!resp.ok) {
    const text = (await resp.text().catch(() => '')).trim();
    console.error(`API ${method} failed:`, _baseUrl + path, resp.status, resp.statusText, text);
    throw new ApiError(resp.status, text ? `${resp.status} ${resp.statusText}: ${text}` : `${resp.status} ${resp.statusText}`);
  }
  const text = await resp.text();
  if (!text) return {} as T;
  return JSON.parse(text) as T;
}

const patch = <T,>(path: string, body: unknown) => mutate<T>('PATCH', path, body);
const post = <T,>(path: string, body: unknown) => mutate<T>('POST', path, body);
const put = <T,>(path: string, body: unknown) => mutate<T>('PUT', path, body);

async function del(path: string): Promise<void> {
  console.log('API DELETE:', _baseUrl + path);
  const resp = await _fetch(_baseUrl + path, { method: 'DELETE' });
  if (!resp.ok) {
    const text = (await resp.text().catch(() => '')).trim();
    console.error('API DELETE failed:', _baseUrl + path, resp.status, resp.statusText, text);
    throw new ApiError(resp.status, text ? `${resp.status} ${resp.statusText}: ${text}` : `${resp.status} ${resp.statusText}`);
  }
  // Consume the body even for DELETE to avoid potential fetch issues
  await resp.text();
}

// --- Read API ---

export const listTargets = () => get<TargetSummary[]>('/api/v1/targets');
export const listImageSets = () => get<ImageSetInventoryRow[]>('/api/v1/imagesets');

export const createMirrorTarget = (payload: CreateMirrorTargetPayload) =>
  post<CreateMirrorTargetResponse>('/api/v1/targets', payload);

export const createImageSet = (payload: CreateImageSetPayload) =>
  post<CreateImageSetResponse>('/api/v1/imagesets', payload);

export const attachImageSet = (
  namespace: string,
  targetName: string,
  imageSetName: string,
  expectedGeneration?: number,
) =>
  patch<void>(
    `/api/v1/targets/${encodeURIComponent(namespace)}/${encodeURIComponent(targetName)}/imagesets/${encodeURIComponent(imageSetName)}/attach`,
    expectedGeneration !== undefined ? { expectedGeneration } : {},
  );

export const detachImageSet = (namespace: string, targetName: string, imageSetName: string) =>
  patch<void>(`/api/v1/targets/${encodeURIComponent(namespace)}/${encodeURIComponent(targetName)}/imagesets/${encodeURIComponent(imageSetName)}/detach`, {});

function normalizeTargetDetail(t: TargetDetail): TargetDetail {
  return {
    ...t,
    conditions: t.conditions ?? [],
    imageSets: (t.imageSets ?? []).map((is) => ({
      ...is,
      resources: is.resources ?? [],
      catalogs: is.catalogs ?? [],
    })),
    resources: t.resources ?? [],
    catalogs: (t.catalogs ?? []).map((c) => ({
      ...c,
      imageSets: c.imageSets ?? [],
    })),
  };
}

export const getTarget = (name: string) =>
  get<TargetDetail>(`/api/v1/targets/${name}`).then(normalizeTargetDetail);

export const getImageFailures = (targetName: string) =>
  get<ImageFailuresResponse>(`/api/v1/targets/${targetName}/image-failures`);

export const getFilteredPackages = (targetName: string, slug: string) =>
  get<CatalogPackagesResponse>(`/api/v1/targets/${targetName}/catalogs/${slug}/packages.json`);

export const getMirrorTargetSpec = (namespace: string, targetName: string) =>
  get<MirrorTargetSpecWire>(`/api/v1/targets/${namespace}/${targetName}/spec`);

// The endpoint has JSON merge-patch semantics: absent fields are left
// unchanged, null resets a field to its default. Send cleared optional fields
// as null so clearing a field in the form resets it instead of keeping the
// old value.
export const patchMirrorTargetSpec = (namespace: string, targetName: string, spec: MirrorTargetSpecPatch) =>
  patch<void>(`/api/v1/targets/${encodeURIComponent(namespace)}/${encodeURIComponent(targetName)}/spec`, spec);

export const getMirrorTargetCleanup = (namespace: string, targetName: string) =>
  get<TargetCleanupResponse>(`/api/v1/targets/${encodeURIComponent(namespace)}/${encodeURIComponent(targetName)}/cleanup`);

export const patchMirrorTargetCleanup = (namespace: string, targetName: string, policy: CleanupPolicy) =>
  patch<void>(`/api/v1/targets/${encodeURIComponent(namespace)}/${encodeURIComponent(targetName)}/cleanup`, { policy });

export const getUpstreamPackages = (targetName: string, slug: string) =>
  get<CatalogPackagesResponse>(`/api/v1/targets/${targetName}/catalogs/${slug}/upstream-packages.json`);

export const getPackageConstraints = (namespace: string, imageSetName: string, slug: string) =>
  get<PackageConstraint[]>(`/api/v1/imagesets/${namespace}/${imageSetName}/catalogs/${slug}/packages`);

// --- Edit API ---

export interface PackagePatchBody {
  packages: PackageConstraint[];
  exclude: string[];
}

export const patchCatalogPackages = (
  namespace: string,
  imageSetName: string,
  slug: string,
  body: PackagePatchBody,
) => patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/catalogs/${slug}/packages`, body);

export const triggerRecollect = (namespace: string, imageSetName: string) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/recollect`, {});

export const triggerForceResync = (namespace: string, imageSetName: string) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/force-resync`, {});

export const deleteImageSet = (namespace: string, imageSetName: string) =>
  del(`/api/v1/imagesets/${namespace}/${imageSetName}`);

export async function fetchRawText(path: string): Promise<string> {
  const resp = await _fetch(_baseUrl + path);
  if (!resp.ok) throw new Error(`${resp.status} ${resp.statusText}`);
  return resp.text();
}

export const getReleases = (namespace: string, imageSetName: string) =>
  get<ReleaseSpec>(`/api/v1/imagesets/${namespace}/${imageSetName}/releases`);

export const patchReleases = (namespace: string, imageSetName: string, body: ReleaseSpec) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/releases`, body);

/** Fetch the list of available OCP/OKD release channels.
 *  The backend queries openshift/cincinnati-graph-data (cached 1h),
 *  falls back to the oc-mirror-ocp-versions ConfigMap, then hardcoded defaults. */
export const getOcpChannels = () => get<OcpChannelEntry[]>('/api/v1/releases/channels');

export const getHelmRepositories = (namespace: string, imageSetName: string) =>
  get<{ repositories: HelmRepository[] }>(`/api/v1/imagesets/${namespace}/${imageSetName}/helm`);

export const patchHelmRepositories = (namespace: string, imageSetName: string, repositories: HelmRepository[]) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/helm`, { repositories });

export const getBlockedImages = (namespace: string, imageSetName: string) =>
  get<BlockedImagesSpec>(`/api/v1/imagesets/${namespace}/${imageSetName}/blocked-images`);

export const patchBlockedImages = (namespace: string, imageSetName: string, blockedImages: string[], regexPatterns?: string[]) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/blocked-images`, { blockedImages, regexPatterns });

export const getAdditionalImages = (namespace: string, imageSetName: string) =>
  get<AdditionalImagesSpec>(`/api/v1/imagesets/${namespace}/${imageSetName}/additional-images`);

export const patchAdditionalImages = (namespace: string, imageSetName: string, additionalImages: AdditionalImageEntry[]) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/additional-images`, { additionalImages });

export const getOperators = (namespace: string, imageSetName: string) =>
  get<OperatorsSpec>(`/api/v1/imagesets/${namespace}/${imageSetName}/operators`);

export const patchOperators = (namespace: string, imageSetName: string, operators: OperatorEntry[]) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/operators`, { operators });

export const getImageSetSettings = (namespace: string, imageSetName: string) =>
  get<ImageSetSettings>(`/api/v1/imagesets/${namespace}/${imageSetName}/settings`);

export const patchImageSetSettings = (namespace: string, imageSetName: string, settings: Partial<ImageSetSettings>) =>
  patch<void>(`/api/v1/imagesets/${namespace}/${imageSetName}/settings`, settings);

export const getImageSetHealth = (namespace: string, name: string) =>
  get<ImageSetHealth>(`/api/v1/imagesets/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/health`);

export const getImageQueue = (query: URLSearchParams) => get<ImageQueuePage>(`/api/v1/image-queue?${query}`);

// --- MirrorExport API ---

function normalizeMirrorExportDetail(d: MirrorExportDetail): MirrorExportDetail {
  return {
    ...d,
    conditions: d.conditions ?? [],
    artifacts: d.artifacts ?? [],
    spec: {
      mirror: d.spec?.mirror ?? {},
      source: d.spec?.source,
      destination: d.spec?.destination ?? { registry: '' },
    },
  };
}

export const listMirrorExports = () => get<MirrorExportSummary[]>('/api/v1/exports');

export const getMirrorExport = (name: string) =>
  get<MirrorExportDetail>(`/api/v1/exports/${encodeURIComponent(name)}`).then(normalizeMirrorExportDetail);

export const createMirrorExport = (body: CreateMirrorExportRequest) =>
  post<MirrorExportDetail>('/api/v1/exports', body).then(normalizeMirrorExportDetail);

export const updateMirrorExport = (name: string, body: UpdateMirrorExportRequest) =>
  put<MirrorExportDetail>(`/api/v1/exports/${encodeURIComponent(name)}`, body).then(normalizeMirrorExportDetail);

export const deleteMirrorExport = (name: string) =>
  del(`/api/v1/exports/${encodeURIComponent(name)}`);
