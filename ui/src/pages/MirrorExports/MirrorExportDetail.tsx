import React, { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Breadcrumb,
  BreadcrumbItem,
  Button,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  EmptyState,
  EmptyStateBody,
  Flex,
  FlexItem,
  Label,
  Spinner,
  Tab,
  Tabs,
  TabTitleText,
  Title,
} from '@patternfly/react-core';
import { Table, Thead, Tr, Th, Tbody, Td } from '@patternfly/react-table';
import {
  CheckCircleIcon,
  CopyIcon,
  DownloadIcon,
  ExclamationCircleIcon,
  ExclamationTriangleIcon,
  EyeIcon,
  EyeSlashIcon,
  InProgressIcon,
  PendingIcon,
} from '@patternfly/react-icons';
import { Link, useParams } from '@router';
import { ConfirmationModal } from '@compat';
import {
  ApiError,
  deleteMirrorExport,
  fetchRawText,
  getMirrorExport,
  updateMirrorExport,
} from '../../api/client';
import type {
  MirrorExportArtifact,
  MirrorExportDetail as MirrorExportDetailType,
  MirrorExportRenderState,
  MirrorExportSpec,
} from '../../api/types';
import { MirrorExportEditor } from './MirrorExportEditor';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

const RENDER_STATE_META: Record<
  MirrorExportRenderState,
  { color: 'green' | 'blue' | 'red' | 'grey'; label: string; icon: React.ReactNode }
> = {
  rendered: { color: 'green', label: 'Rendered', icon: <CheckCircleIcon /> },
  rendering: { color: 'blue', label: 'Rendering', icon: <InProgressIcon /> },
  failed: { color: 'red', label: 'Failed', icon: <ExclamationCircleIcon /> },
  pending: { color: 'grey', label: 'Pending', icon: <PendingIcon /> },
};

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

const ArtifactRow: React.FC<{
  exportName: string;
  artifact: MirrorExportArtifact;
  artifactVersion: string;
  stale: boolean;
}> = ({ exportName, artifact, artifactVersion, stale }) => {
  const [expanded, setExpanded] = useState(false);
  const [content, setContent] = useState<string | null>(null);
  const [contentVersion, setContentVersion] = useState<string | null>(null);
  const [fetching, setFetching] = useState(false);
  const [copied, setCopied] = useState(false);
  const [fetchError, setFetchError] = useState<string | null>(null);

  const loadContent = useCallback(async (): Promise<string | null> => {
    setFetching(true);
    setFetchError(null);
    try {
      const text = await fetchRawText(artifact.url);
      setContent(text);
      setContentVersion(artifactVersion);
      return text;
    } catch (e: unknown) {
      setFetchError(e instanceof Error ? e.message : String(e));
      return null;
    } finally {
      setFetching(false);
    }
  }, [artifact.url, artifactVersion]);

  useEffect(() => {
    if (contentVersion !== null && contentVersion !== artifactVersion) {
      setContent(null);
      setContentVersion(null);
      if (expanded) {
        void loadContent();
      }
    }
  }, [artifactVersion, contentVersion, expanded, loadContent]);

  const ensureContent = async (): Promise<string | null> => {
    if (content !== null && contentVersion === artifactVersion) return content;
    return loadContent();
  };

  const handleCopy = async () => {
    const text = await ensureContent();
    if (text === null) return;
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      /* clipboard unavailable */
    }
  };

  const handleTogglePreview = async () => {
    if (!expanded) {
      const text = await ensureContent();
      if (text === null) return;
    }
    setExpanded((v) => !v);
  };

  const handleDownload = async () => {
    const text = await ensureContent();
    if (text === null) return;
    const blob = new Blob([text], { type: artifact.mediaType });
    const objectUrl = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = objectUrl;
    a.download = `${exportName}-${artifact.key}`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objectUrl);
  };

  const badgeColor: 'blue' | 'orange' | 'grey' =
    artifact.format === 'yaml' ? 'blue' : artifact.format === 'json' ? 'orange' : 'grey';

  return (
    <div className="mirror-resource-row">
      <Flex
        alignItems={{ default: 'alignItemsCenter' }}
        flexWrap={{ default: 'wrap' }}
        gap={{ default: 'gapSm' }}
      >
        <FlexItem>
          <Label isCompact color={badgeColor}>{artifact.format}</Label>
        </FlexItem>
        {stale && (
          <FlexItem>
            <Label isCompact color="orange" icon={<ExclamationTriangleIcon />}>Stale</Label>
          </FlexItem>
        )}
        <FlexItem grow={{ default: 'grow' }}>
          <span className="mirror-resource-name">{artifact.label}</span>
          <code className="mirror-mono mirror-resource-url">
            {artifact.key} · {formatBytes(artifact.sizeBytes)}
          </code>
        </FlexItem>
        <FlexItem>
          <Flex gap={{ default: 'gapXs' }} flexWrap={{ default: 'nowrap' }}>
            <FlexItem>
              {fetching ? (
                <Spinner size="sm" />
              ) : (
                <Button
                  variant="plain"
                  size="sm"
                  title={copied ? 'Copied!' : `Copy ${artifact.key}`}
                  onClick={handleCopy}
                  className={copied ? 'mirror-copy-btn--done' : undefined}
                >
                  <CopyIcon />
                  <span className="mirror-copy-label">{copied ? ' Copied' : ' Copy'}</span>
                </Button>
              )}
            </FlexItem>
            <FlexItem>
              <Button
                variant="plain"
                size="sm"
                title={expanded ? 'Hide preview' : 'Preview artifact'}
                onClick={handleTogglePreview}
              >
                {expanded ? <EyeSlashIcon /> : <EyeIcon />}
                <span className="mirror-copy-label">{expanded ? ' Hide' : ' View'}</span>
              </Button>
            </FlexItem>
            <FlexItem>
              <Button
                variant="plain"
                size="sm"
                title={`Download ${artifact.key}`}
                onClick={handleDownload}
              >
                <DownloadIcon />
                <span className="mirror-copy-label"> Download</span>
              </Button>
            </FlexItem>
          </Flex>
        </FlexItem>
      </Flex>

      {fetchError && (
        <div className="mirror-resource-error">Failed to fetch artifact: {fetchError}</div>
      )}

      {expanded && content !== null && (
        <pre className="mirror-yaml mirror-resource-preview">{content}</pre>
      )}
    </div>
  );
};

export const MirrorExportDetail: React.FC = () => {
  const params = useParams<{ name?: string }>();
  const name =
    params.name ||
    decodeURIComponent(window.location.pathname.match(/\/oc-mirror\/exports\/([^/]+)/)?.[1] ?? '');

  const [detail, setDetail] = useState<MirrorExportDetailType | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [errorStatus, setErrorStatus] = useState<number | null>(null);
  const [activeTab, setActiveTab] = useState<string | number>('overview');

  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [saveSuccess, setSaveSuccess] = useState<string | null>(null);
  const [editorResetKey, setEditorResetKey] = useState(0);

  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [deleted, setDeleted] = useState(false);

  const load = useCallback(async () => {
    if (!name) return;
    setLoading(true);
    try {
      const value = await getMirrorExport(name);
      setDetail(value);
      setError(null);
      setErrorStatus(null);
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e));
      setErrorStatus(e instanceof ApiError ? e.status : null);
    } finally {
      setLoading(false);
    }
  }, [name]);

  const pollInterval = detail?.renderState === 'rendering' || detail?.stale ? 5_000 : 30_000;

  useEffect(() => {
    if (deleted) return;
    load();
    const interval = setInterval(load, pollInterval);
    return () => clearInterval(interval);
  }, [load, pollInterval, deleted]);

  const handleSave = async ({ spec, baseGeneration }: { name: string; spec: MirrorExportSpec; baseGeneration?: number }) => {
    if (!detail) return;
    setSaving(true);
    setSaveError(null);
    setSaveSuccess(null);
    try {
      const updated = await updateMirrorExport(detail.name, {
        expectedGeneration: baseGeneration,
        spec,
      });
      setDetail(updated);
      setEditorResetKey((k) => k + 1);
      setSaveSuccess(
        'Configuration saved. Existing artifacts are marked stale until the controller finishes rendering the updated spec.',
      );
    } catch (e: unknown) {
      setSaveError(
        e instanceof ApiError && e.status === 409
          ? 'The MirrorExport was changed elsewhere since you started editing. Switch to another tab and back to load the current configuration (your unsaved edits are discarded).'
          : e instanceof Error ? e.message : String(e),
      );
    } finally {
      setSaving(false);
    }
  };

  const confirmDelete = async () => {
    if (!detail || deleting) return;
    setDeleting(true);
    setDeleteError(null);
    try {
      await deleteMirrorExport(detail.name);
      setDeleteOpen(false);
      setDeleted(true);
    } catch (e: unknown) {
      setDeleteError(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(false);
    }
  };

  if (deleted) {
    return (
      <PageSection>
        <Alert variant="success" isInline title={`MirrorExport "${name}" deleted`} style={{ marginBottom: 16 }}>
          The MirrorExport resource and its controller-owned artifacts ConfigMap will be garbage-collected by Kubernetes.
        </Alert>
        <Link to="/oc-mirror/exports">
          <Button variant="primary">Back to Mirror Exports</Button>
        </Link>
      </PageSection>
    );
  }

  if (loading && !detail) {
    return <PageSection><Spinner /></PageSection>;
  }

  if (error && !detail) {
    const title =
      errorStatus === 401 || errorStatus === 403
        ? 'Permission denied loading MirrorExport'
        : errorStatus === 404
          ? `MirrorExport "${name}" not found`
          : 'Failed to load MirrorExport';
    return (
      <PageSection>
        <Breadcrumb style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
          <BreadcrumbItem><Link to="/oc-mirror/exports">Mirror Exports</Link></BreadcrumbItem>
          <BreadcrumbItem isActive>{name}</BreadcrumbItem>
        </Breadcrumb>
        <Alert variant="danger" title={title} isInline style={{ marginBottom: 12 }}>
          {error}
        </Alert>
        <Button variant="link" onClick={load}>Try again</Button>
      </PageSection>
    );
  }

  if (!detail) return null;

  const stateMeta = RENDER_STATE_META[detail.renderState] ?? RENDER_STATE_META.pending;
  const planArtifacts = detail.artifacts.filter((a) => a.category === 'manifest' || a.category === 'buildspec');
  const yamlArtifacts = detail.artifacts.filter((a) => a.category !== 'manifest' && a.category !== 'buildspec');
  const readyCond = detail.conditions.find((c) => c.type === 'Ready');

  return (
    <>
      <PageSection>
        <Breadcrumb style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
          <BreadcrumbItem><Link to="/oc-mirror/exports">Mirror Exports</Link></BreadcrumbItem>
          <BreadcrumbItem isActive>{detail.name}</BreadcrumbItem>
        </Breadcrumb>

        <Flex alignItems={{ default: 'alignItemsCenter' }} style={{ rowGap: 'var(--pf-v6-global--spacer--sm)' }}>
          <FlexItem>
            <Title headingLevel="h1">{detail.name}</Title>
          </FlexItem>
          <FlexItem>
            <code className="mirror-mono mirror-registry-label">{detail.destinationRegistry}</code>
          </FlexItem>
          <FlexItem align={{ default: 'alignRight' }}>
            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
              <FlexItem>
                <Label isCompact color={stateMeta.color} icon={stateMeta.icon}>
                  {stateMeta.label}
                </Label>
              </FlexItem>
              {detail.stale && (
                <FlexItem>
                  <Label isCompact color="orange" icon={<ExclamationTriangleIcon />}>
                    Stale artifacts
                  </Label>
                </FlexItem>
              )}
              <FlexItem>
                <Button variant="secondary" size="sm" onClick={load} isDisabled={loading}>
                  Refresh
                </Button>
              </FlexItem>
              <FlexItem>
                <Button
                  variant="danger"
                  size="sm"
                  onClick={() => {
                    setDeleteError(null);
                    setDeleteOpen(true);
                  }}
                >
                  Delete
                </Button>
              </FlexItem>
            </Flex>
          </FlexItem>
        </Flex>

        <Alert
          variant="info"
          isInline
          title="Resolves without copying images"
          style={{ marginTop: 12 }}
        >
          MirrorExport resolves image references and generates cluster YAML manifests without copying
          image bytes to the destination registry. This is not archive mirror-to-disk / disk-to-mirror parity.
        </Alert>

        {detail.stale && (
          <Alert
            variant="warning"
            isInline
            title="Artifacts are stale after a spec edit"
            style={{ marginTop: 12 }}
          >
            Current spec generation is <strong>{detail.generation || '—'}</strong>, while the last completed
            render observed generation <strong>{detail.observedGeneration || '—'}</strong>. Downloaded artifacts
            reflect an earlier specification until the export build Job completes for the current spec.
          </Alert>
        )}

        {error && (
          <Alert variant="warning" title="Refresh failed; showing the last loaded data" isInline style={{ marginTop: 12 }}>
            {error}
          </Alert>
        )}
        {saveSuccess && (
          <Alert variant="success" title="Configuration saved" isInline style={{ marginTop: 12 }}>
            {saveSuccess}
          </Alert>
        )}
      </PageSection>

      <PageSection padding={{ default: 'noPadding' }}>
        <Tabs
          activeKey={activeTab}
          onSelect={(_e, k) => setActiveTab(k)}
          style={{ borderBottom: '1px solid var(--pf-v6-global--BorderColor--100)', paddingLeft: 24 }}
        >
          <Tab eventKey="overview" title={<TabTitleText>Overview</TabTitleText>} />
          <Tab
            eventKey="artifacts"
            title={
              <TabTitleText>
                Artifacts &amp; Downloads{detail.artifacts.length > 0 ? ` (${detail.artifacts.length})` : ''}
              </TabTitleText>
            }
          />
          <Tab eventKey="configuration" title={<TabTitleText>Configuration</TabTitleText>} />
        </Tabs>
      </PageSection>

      <PageSection>
        {activeTab === 'overview' && (
          <div className="mirror-overview-grid">
            <Card>
              <CardTitle>Render status</CardTitle>
              <CardBody>
                <div className="mirror-stat-grid" style={{ gridTemplateColumns: 'repeat(3, 1fr)', marginTop: 0 }}>
                  <div>
                    <div className="mirror-stat-label">Resolved images</div>
                    <div className="mirror-stat-value">{detail.totalImages.toLocaleString()}</div>
                  </div>
                  <div>
                    <div className="mirror-stat-label">Observed generation</div>
                    <div className="mirror-stat-value">
                      {detail.observedGeneration > 0 ? detail.observedGeneration : '—'}
                    </div>
                  </div>
                  <div>
                    <div className="mirror-stat-label">Spec generation</div>
                    <div className="mirror-stat-value">
                      {detail.generation > 0 ? detail.generation : '—'}
                    </div>
                  </div>
                </div>

                <DescriptionList isCompact style={{ marginTop: 16 }}>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Render state</DescriptionListTerm>
                    <DescriptionListDescription>
                      <Label isCompact color={stateMeta.color} icon={stateMeta.icon}>
                        {stateMeta.label}
                      </Label>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Artifacts ConfigMap</DescriptionListTerm>
                    <DescriptionListDescription>
                      <code className="mirror-mono">{detail.artifactsConfigMap || `${detail.name}-artifacts`}</code>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Artifact availability</DescriptionListTerm>
                    <DescriptionListDescription>
                      <Label
                        isCompact
                        color={
                          detail.artifactStatus === 'ready'
                            ? detail.stale
                              ? 'orange'
                              : 'green'
                            : detail.artifactStatus === 'missing'
                              ? 'grey'
                              : 'red'
                        }
                      >
                        {detail.artifactStatus === 'ready'
                          ? detail.stale
                            ? 'Ready (stale)'
                            : `Ready (${detail.artifacts.length} files)`
                          : detail.artifactStatus === 'forbidden'
                            ? 'Forbidden'
                            : detail.artifactStatus === 'failed'
                              ? 'Render failed'
                              : 'Missing / pending'}
                      </Label>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  {detail.lastRenderedSignature && (
                    <DescriptionListGroup>
                      <DescriptionListTerm>Last rendered signature</DescriptionListTerm>
                      <DescriptionListDescription>
                        <code className="mirror-mono">{detail.lastRenderedSignature}</code>
                      </DescriptionListDescription>
                    </DescriptionListGroup>
                  )}
                </DescriptionList>
              </CardBody>
            </Card>

            <Card>
              <CardTitle>Endpoints &amp; references</CardTitle>
              <CardBody>
                <DescriptionList isCompact>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Namespace</DescriptionListTerm>
                    <DescriptionListDescription>{detail.namespace}</DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Destination registry</DescriptionListTerm>
                    <DescriptionListDescription>
                      <code className="mirror-mono">{detail.spec.destination.registry}</code>{' '}
                      {detail.spec.destination.insecure && <Label isCompact color="orange">insecure</Label>}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Source registry</DescriptionListTerm>
                    <DescriptionListDescription>
                      {detail.spec.source?.registry ? (
                        <>
                          <code className="mirror-mono">{detail.spec.source.registry}</code>{' '}
                          {detail.spec.source.insecure && <Label isCompact color="orange">insecure</Label>}
                        </>
                      ) : (
                        'Upstream registries (default)'
                      )}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Source credentials Secret</DescriptionListTerm>
                    <DescriptionListDescription>
                      {detail.spec.source?.authSecret ? (
                        <>
                          <code className="mirror-mono">{detail.spec.source.authSecret}</code>{' '}
                          <span className="mirror-sub-text">(reference only — contents never revealed)</span>
                        </>
                      ) : (
                        'None'
                      )}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Source CA bundle ConfigMap</DescriptionListTerm>
                    <DescriptionListDescription>
                      {detail.spec.source?.caBundle?.configMapName ? (
                        <code className="mirror-mono">
                          {detail.spec.source.caBundle.configMapName}
                          {detail.spec.source.caBundle.key ? ` (${detail.spec.source.caBundle.key})` : ' (ca-bundle.crt)'}
                        </code>
                      ) : (
                        'None'
                      )}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                </DescriptionList>
              </CardBody>
            </Card>

            <Card className="mirror-overview-full">
              <CardTitle>Render conditions</CardTitle>
              <CardBody style={{ padding: 0 }}>
                {detail.conditions.length === 0 ? (
                  <div className="mirror-empty-body">No render conditions reported yet.</div>
                ) : (
                  <Table aria-label="Render conditions" variant="compact">
                    <Thead>
                      <Tr>
                        <Th>Type</Th>
                        <Th>Status</Th>
                        <Th>Reason</Th>
                        <Th>Observed gen</Th>
                        <Th>Message</Th>
                      </Tr>
                    </Thead>
                    <Tbody>
                      {detail.conditions.map((c) => (
                        <Tr key={c.type}>
                          <Td dataLabel="Type"><strong>{c.type}</strong></Td>
                          <Td dataLabel="Status">
                            <Label
                              isCompact
                              color={
                                c.status === 'True'
                                  ? 'green'
                                  : c.reason === 'ExportBuildRunning'
                                    ? 'blue'
                                    : 'red'
                              }
                            >
                              {c.status}
                            </Label>
                          </Td>
                          <Td dataLabel="Reason"><code className="mirror-mono">{c.reason || '—'}</code></Td>
                          <Td dataLabel="Observed gen">{c.observedGeneration || '—'}</Td>
                          <Td dataLabel="Message">{c.message || '—'}</Td>
                        </Tr>
                      ))}
                    </Tbody>
                  </Table>
                )}
              </CardBody>
            </Card>
          </div>
        )}

        {activeTab === 'artifacts' && (
          <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
            {detail.artifactStatus === 'forbidden' && (
              <FlexItem>
                <Alert variant="danger" isInline title="Access to rendered artifacts is forbidden">
                  {detail.artifactError ||
                    `Your user account does not have permission to read ConfigMap "${detail.artifactsConfigMap}".`}
                  {' '}Request read access to ConfigMaps in namespace{' '}
                  <code className="mirror-mono">{detail.namespace}</code> to inspect or download artifacts.
                </Alert>
              </FlexItem>
            )}

            {detail.artifactStatus === 'failed' && (
              <FlexItem>
                <Alert variant="danger" isInline title="Latest render failed">
                  {readyCond?.reason && (
                    <>
                      <code className="mirror-mono">{readyCond.reason}</code>:{' '}
                    </>
                  )}
                  {detail.artifactError ||
                    readyCond?.message ||
                    'The export build Job failed. Inspect the export-build Job and Pod logs for details.'}
                  {detail.artifacts.length > 0 && (
                    <div style={{ marginTop: 8 }}>
                      Artifacts from a previous successful render are shown below and marked <strong>Stale</strong>.
                    </div>
                  )}
                </Alert>
              </FlexItem>
            )}

            {detail.artifactStatus === 'missing' && (
              <FlexItem>
                <Card>
                  <CardBody>
                    <EmptyState>
                      <Title headingLevel="h3">
                        {detail.renderState === 'rendering'
                          ? 'Export build Job is running'
                          : 'No rendered artifacts available yet'}
                      </Title>
                      <EmptyStateBody>
                        {detail.renderState === 'rendering'
                          ? `The controller is resolving content and will write manifest.json, buildspec.json, and cluster YAMLs to ConfigMap "${detail.artifactsConfigMap}".`
                          : `Artifacts ConfigMap "${detail.artifactsConfigMap}" has not been populated yet.`}
                      </EmptyStateBody>
                    </EmptyState>
                  </CardBody>
                </Card>
              </FlexItem>
            )}

            {planArtifacts.length > 0 && (
              <FlexItem>
                <Card>
                  <CardHeader>
                    <CardTitle>
                      <Title headingLevel="h3">Resolved export plans</Title>
                      <small>
                        Feed <code className="mirror-mono">manifest.json</code> to your copy tool (e.g.{' '}
                        <code className="mirror-mono">skopeo</code>, <code className="mirror-mono">oc image mirror</code>)
                        and <code className="mirror-mono">buildspec.json</code> to your catalog/graph builder.
                      </small>
                    </CardTitle>
                  </CardHeader>
                  <CardBody style={{ paddingTop: 0 }}>
                    <div className="mirror-resource-list">
                      {planArtifacts.map((a) => (
                        <ArtifactRow
                          key={a.key}
                          exportName={detail.name}
                          artifact={a}
                          artifactVersion={`${detail.artifactsResourceVersion ?? ''}:${detail.lastRenderedSignature ?? ''}:${a.sizeBytes}`}
                          stale={detail.stale}
                        />
                      ))}
                    </div>
                  </CardBody>
                </Card>
              </FlexItem>
            )}

            {yamlArtifacts.length > 0 && (
              <FlexItem>
                <Card>
                  <CardHeader>
                    <CardTitle>
                      <Title headingLevel="h3">Generated cluster manifests</Title>
                      <small>
                        Apply these YAMLs to the disconnected target cluster after transferring images and building catalogs.
                      </small>
                    </CardTitle>
                  </CardHeader>
                  <CardBody style={{ paddingTop: 0 }}>
                    <div className="mirror-resource-list">
                      {yamlArtifacts.map((a) => (
                        <ArtifactRow
                          key={a.key}
                          exportName={detail.name}
                          artifact={a}
                          artifactVersion={`${detail.artifactsResourceVersion ?? ''}:${detail.lastRenderedSignature ?? ''}:${a.sizeBytes}`}
                          stale={detail.stale}
                        />
                      ))}
                    </div>
                  </CardBody>
                </Card>
              </FlexItem>
            )}
          </Flex>
        )}

        {activeTab === 'configuration' && (
          <MirrorExportEditor
            key={`${detail.namespace}/${detail.name}-${editorResetKey}`}
            mode="edit"
            initialName={detail.name}
            namespace={detail.namespace}
            initialSpec={detail.spec}
            initialGeneration={detail.generation}
            saving={saving}
            error={saveError}
            onSubmit={handleSave}
          />
        )}
      </PageSection>

      <ConfirmationModal
        isOpen={deleteOpen}
        onClose={() => { if (!deleting) setDeleteOpen(false); }}
        title="Delete this MirrorExport?"
        footer={
          <div className="mirror-modal-actions">
            <Button variant="danger" onClick={confirmDelete} isLoading={deleting} isDisabled={deleting}>
              Delete MirrorExport
            </Button>
            <Button variant="link" onClick={() => setDeleteOpen(false)} isDisabled={deleting}>
              Cancel
            </Button>
          </div>
        }
      >
        <p>
          Delete MirrorExport <strong>{detail.name}</strong> in namespace{' '}
          <code className="mirror-mono">{detail.namespace}</code>? Its controller-owned artifacts ConfigMap
          (<code className="mirror-mono">{detail.artifactsConfigMap}</code>) and export build Job will be removed.
          No registry images are deleted.
        </p>
        {deleteError && (
          <Alert variant="danger" title="Could not delete MirrorExport" isInline style={{ marginTop: 12 }}>
            {deleteError}
          </Alert>
        )}
      </ConfirmationModal>
    </>
  );
};
