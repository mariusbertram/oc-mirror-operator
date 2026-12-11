import React, { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  EmptyState,
  EmptyStateBody,
  EmptyStateVariant,
  Flex,
  FlexItem,
  FormSelect,
  FormSelectOption,
  Label,
  SearchInput,
  Spinner,
  Title,
  Toolbar,
  ToolbarContent,
  ToolbarItem,
} from '@patternfly/react-core';
import { Table, Thead, Tr, Th, Tbody, Td } from '@patternfly/react-table';
import {
  CheckCircleIcon,
  ExclamationCircleIcon,
  ExclamationTriangleIcon,
  InProgressIcon,
  PendingIcon,
} from '@patternfly/react-icons';
import { Link } from '@router';
import { ApiError, createMirrorExport, listMirrorExports } from '../../api/client';
import type { MirrorExportRenderState, MirrorExportSpec, MirrorExportSummary } from '../../api/types';
import { MirrorExportEditor } from './MirrorExportEditor';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

const EMPTY_SPEC: MirrorExportSpec = {
  destination: { registry: '' },
  mirror: {},
};

const RENDER_STATE_META: Record<
  MirrorExportRenderState,
  { color: 'green' | 'blue' | 'red' | 'grey'; label: string; icon: React.ReactNode }
> = {
  rendered: { color: 'green', label: 'Rendered', icon: <CheckCircleIcon /> },
  rendering: { color: 'blue', label: 'Rendering', icon: <InProgressIcon /> },
  failed: { color: 'red', label: 'Failed', icon: <ExclamationCircleIcon /> },
  pending: { color: 'grey', label: 'Pending', icon: <PendingIcon /> },
};

export const MirrorExportList: React.FC = () => {
  const [exportsList, setExportsList] = useState<MirrorExportSummary[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [forbidden, setForbidden] = useState(false);
  const [search, setSearch] = useState('');
  const [statusFilter, setStatusFilter] = useState('all');

  const [creating, setCreating] = useState(false);
  const [createSaving, setCreateSaving] = useState(false);
  const [createError, setCreateError] = useState<string | null>(null);
  const [createdNotice, setCreatedNotice] = useState<{ name: string; namespace: string } | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    setForbidden(false);
    try {
      const items = await listMirrorExports();
      setExportsList(items ?? []);
      setLoaded(true);
    } catch (e: unknown) {
      if (e instanceof ApiError && (e.status === 401 || e.status === 403)) {
        setForbidden(true);
      }
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
    const interval = setInterval(load, 30_000);
    return () => clearInterval(interval);
  }, [load]);

  const defaultNamespace = exportsList[0]?.namespace;

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return exportsList.filter((exp) => {
      if (statusFilter === 'stale' && !exp.stale) return false;
      if (statusFilter !== 'all' && statusFilter !== 'stale' && exp.renderState !== statusFilter) return false;
      if (!q) return true;
      return `${exp.namespace}/${exp.name} ${exp.destinationRegistry} ${exp.sourceRegistry ?? ''}`
        .toLowerCase()
        .includes(q);
    });
  }, [exportsList, search, statusFilter]);

  const handleCreate = async ({ name, spec }: { name: string; spec: MirrorExportSpec }) => {
    setCreateSaving(true);
    setCreateError(null);
    try {
      const created = await createMirrorExport({ name, spec });
      setCreating(false);
      setCreatedNotice({ name: created.name, namespace: created.namespace });
      await load();
    } catch (e: unknown) {
      setCreateError(e instanceof Error ? e.message : String(e));
    } finally {
      setCreateSaving(false);
    }
  };

  if (loading && !loaded) {
    return <PageSection><Spinner /></PageSection>;
  }

  return (
    <PageSection>
      <Flex
        alignItems={{ default: 'alignItemsFlexStart' }}
        gap={{ default: 'gapMd' }}
        style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}
      >
        <FlexItem grow={{ default: 'grow' }}>
          <div>
            <Title headingLevel="h1">Mirror Exports</Title>
            <p>
              MirrorExport resolves image plans and cluster manifests without copying images.
            </p>
          </div>
        </FlexItem>
        <FlexItem>
          <Flex gap={{ default: 'gapSm' }}>
            {!creating && (
              <FlexItem>
                <Button
                  variant="primary"
                  onClick={() => {
                    setCreateError(null);
                    setCreatedNotice(null);
                    setCreating(true);
                  }}
                >
                  Create MirrorExport
                </Button>
              </FlexItem>
            )}
            <FlexItem>
              <Button variant="secondary" onClick={load} isDisabled={loading}>
                Refresh
              </Button>
            </FlexItem>
          </Flex>
        </FlexItem>
      </Flex>

      <Alert
        variant="info"
        isInline
        title="Resolves without copying images (not archive M2D/D2M)"
        style={{ marginBottom: 16 }}
      >
        A MirrorExport runs a one-shot resolution Job and publishes downloadable plans (
        <code className="mirror-mono">manifest.json</code>, <code className="mirror-mono">buildspec.json</code>)
        and generated cluster YAMLs (<code className="mirror-mono">idms.yaml</code>,{' '}
        <code className="mirror-mono">itms.yaml</code>, catalog and UpdateService manifests) to a ConfigMap.
        It does not copy image layers or create mirror-to-disk / disk-to-mirror archives.
      </Alert>

      {createdNotice && (
        <Alert
          variant="success"
          isInline
          title={`MirrorExport "${createdNotice.name}" created`}
          style={{ marginBottom: 16 }}
        >
          The controller will start an export build Job to resolve content in namespace{' '}
          <code className="mirror-mono">{createdNotice.namespace}</code>.{' '}
          <Link to={`/oc-mirror/exports/${encodeURIComponent(createdNotice.name)}`} className="mirror-link-strong">
            Open {createdNotice.name}
          </Link>
        </Alert>
      )}

      {creating ? (
        <div>
          <Title headingLevel="h2" style={{ marginBottom: 12 }}>Create MirrorExport</Title>
          <MirrorExportEditor
            mode="create"
            namespace={defaultNamespace}
            initialSpec={EMPTY_SPEC}
            saving={createSaving}
            error={createError}
            onSubmit={handleCreate}
            onCancel={() => {
              setCreating(false);
              setCreateError(null);
            }}
          />
        </div>
      ) : (
        <>
          {error && (
            <Alert
              variant={loaded ? 'warning' : 'danger'}
              title={
                forbidden
                  ? 'Permission denied loading MirrorExports'
                  : loaded
                    ? 'Refresh failed; showing the last loaded data'
                    : 'Failed to load MirrorExports'
              }
              isInline
              style={{ marginBottom: 16 }}
            >
              {error}
            </Alert>
          )}

          {!loaded && error ? null : (
            <>
              <Toolbar>
                <ToolbarContent className="mirror-filter-toolbar">
                  <ToolbarItem>
                    <SearchInput
                      placeholder="Filter by name, destination or source…"
                      value={search}
                      onChange={(_e, v) => setSearch(v)}
                      onClear={() => setSearch('')}
                    />
                  </ToolbarItem>
                  <ToolbarItem>
                    <FormSelect
                      value={statusFilter}
                      onChange={(_e, v) => setStatusFilter(v)}
                      aria-label="Filter by render status"
                      style={{ minWidth: 180 }}
                    >
                      <FormSelectOption value="all" label="All statuses" />
                      <FormSelectOption value="rendered" label="Rendered" />
                      <FormSelectOption value="rendering" label="Rendering" />
                      <FormSelectOption value="failed" label="Failed" />
                      <FormSelectOption value="pending" label="Pending" />
                      <FormSelectOption value="stale" label="Stale artifacts" />
                    </FormSelect>
                  </ToolbarItem>
                  <ToolbarItem className="mirror-toolbar-pagination" variant="pagination">
                    <span className="mirror-toolbar-count">
                      {filtered.length} of {exportsList.length}
                    </span>
                  </ToolbarItem>
                </ToolbarContent>
              </Toolbar>

              {filtered.length === 0 ? (
                <EmptyState variant={EmptyStateVariant.lg}>
                  <Title headingLevel="h2">
                    {exportsList.length === 0 ? 'No MirrorExports found' : 'No MirrorExports match filter'}
                  </Title>
                  <EmptyStateBody>
                    {exportsList.length === 0
                      ? 'Create a MirrorExport to resolve release, operator, Helm, and additional image plans for an offline destination without copying image bytes.'
                      : 'Clear the filter to see all MirrorExports.'}
                  </EmptyStateBody>
                </EmptyState>
              ) : (
                <Table aria-label="Mirror Exports" variant="compact">
                  <Thead>
                    <Tr>
                      <Th>Name</Th>
                      <Th>Destination</Th>
                      <Th>Generation</Th>
                      <Th>Render status</Th>
                      <Th>Resolved images</Th>
                    </Tr>
                  </Thead>
                  <Tbody>
                    {filtered.map((exp) => {
                      const stateMeta = RENDER_STATE_META[exp.renderState] ?? RENDER_STATE_META.pending;
                      const readyCond = (exp.conditions ?? []).find((c) => c.type === 'Ready');
                      return (
                        <Tr key={`${exp.namespace}/${exp.name}`}>
                          <Td dataLabel="Name">
                            <Link to={`/oc-mirror/exports/${encodeURIComponent(exp.name)}`} className="mirror-link-strong">
                              {exp.name}
                            </Link>
                            <div className="mirror-sub-text">{exp.namespace}</div>
                          </Td>
                          <Td dataLabel="Destination">
                            <code className="mirror-mono">{exp.destinationRegistry}</code>
                            {exp.sourceRegistry && (
                              <div className="mirror-sub-text">
                                Source: <code className="mirror-mono">{exp.sourceRegistry}</code>
                              </div>
                            )}
                          </Td>
                          <Td dataLabel="Generation">
                            <Flex gap={{ default: 'gapXs' }} alignItems={{ default: 'alignItemsCenter' }}>
                              <FlexItem>
                                <span>
                                  {exp.observedGeneration > 0 ? exp.observedGeneration : '—'} / {exp.generation > 0 ? exp.generation : '—'}
                                </span>
                              </FlexItem>
                              {exp.stale && (
                                <FlexItem>
                                  <Label isCompact color="orange" icon={<ExclamationTriangleIcon />}>
                                    Stale
                                  </Label>
                                </FlexItem>
                              )}
                            </Flex>
                          </Td>
                          <Td dataLabel="Render status">
                            <Label isCompact color={stateMeta.color} icon={stateMeta.icon}>
                              {stateMeta.label}
                            </Label>
                            {readyCond?.reason && (
                              <div className="mirror-sub-text">
                                <code className="mirror-mono">{readyCond.reason}</code>
                              </div>
                            )}
                          </Td>
                          <Td dataLabel="Resolved images">
                            {exp.totalImages.toLocaleString()}
                          </Td>
                        </Tr>
                      );
                    })}
                  </Tbody>
                </Table>
              )}
            </>
          )}
        </>
      )}
    </PageSection>
  );
};
