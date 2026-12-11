import React, { useEffect, useMemo, useState } from 'react';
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
import { Link } from '@router';
import { listImageSets, getApiUrl } from '../../api/client';
import type { CreateImageSetResponse, ImageSetInventoryRow } from '../../api/types';
import { StatusPill, computeStatus } from '../../components/StatusPill';
import { ProgressBar } from '../../components/ProgressBar';
import { CreateImageSetModal } from '../../components/CreateImageSetModal';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

const allTargets = '';
const unboundTarget = ':unbound';

export const ImageSetList: React.FC = () => {
  const [rows, setRows] = useState<ImageSetInventoryRow[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState('');
  const [filterTarget, setFilterTarget] = useState(allTargets);
  const [createOpen, setCreateOpen] = useState(false);
  const [createdBanner, setCreatedBanner] = useState<CreateImageSetResponse | null>(null);

  const load = async () => {
    setLoading(true);
    setError(null);
    try {
      setRows(await listImageSets());
      setLoaded(true);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    load();
    const interval = setInterval(load, 30_000);
    return () => clearInterval(interval);
  }, []);

  const targetKeys = useMemo(() => Array.from(new Set(rows.flatMap((row) =>
    row.targetName ? [`${row.namespace}/${row.targetName}`] : [],
  ))).sort(), [rows]);

  const consoleResourcesAvailable = Boolean(getApiUrl(''));
  const imageSetKind = 'mirror.openshift.io~v1alpha1~ImageSet';
  const filtered = useMemo(
    () =>
      rows.filter(
        (is) =>
          (filterTarget === allTargets || (filterTarget === unboundTarget && !is.targetName)
            || `${is.namespace}/${is.targetName}` === filterTarget) &&
          (!search.trim() || `${is.namespace}/${is.name}`.toLowerCase().includes(search.trim().toLowerCase())),
      ),
    [rows, search, filterTarget],
  );

  if (loading && !loaded) {
    return <PageSection><Spinner /></PageSection>;
  }

  const defaultNamespace = rows[0]?.namespace ?? '';

  const handleCreated = (created: CreateImageSetResponse) => {
    setCreateOpen(false);
    setCreatedBanner(created);
    load();
  };

  return (
    <PageSection>
      <Flex alignItems={{ default: 'alignItemsFlexStart' }} gap={{ default: 'gapMd' }} style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
        <FlexItem grow={{ default: 'grow' }}>
          <div>
            <Title headingLevel="h1">ImageSets</Title>
            <p>
              An ImageSet declares a slice of releases, operator catalogs, and additional images to mirror.
            </p>
          </div>
        </FlexItem>
        <FlexItem>
          <Flex gap={{ default: 'gapSm' }}>
            <FlexItem>
              <Button variant="primary" onClick={() => setCreateOpen(true)}>
                Create ImageSet
              </Button>
            </FlexItem>
            <FlexItem>
              <Button variant="secondary" onClick={load} isDisabled={loading}>Refresh</Button>
            </FlexItem>
          </Flex>
        </FlexItem>
      </Flex>

      {createdBanner && (
        <Alert
          variant="success"
          isInline
          title={`ImageSet "${createdBanner.name}" created in ${createdBanner.namespace}`}
          style={{ marginBottom: 12 }}
        >
          Attach it to a Mirror Target from the target&apos;s ImageSets tab to start mirroring.
        </Alert>
      )}

      {error && (
        <Alert variant={loaded ? 'warning' : 'danger'}
          title={loaded ? 'Refresh failed; showing the last loaded data' : 'Failed to load ImageSets'} isInline>{error}</Alert>
      )}
      {!loaded && error ? null : <>
        <Toolbar>
          <ToolbarContent className="mirror-filter-toolbar">
            <ToolbarItem>
              <SearchInput
                placeholder="Filter by name or namespace…"
                value={search}
                onChange={(_e, v) => setSearch(v)}
                onClear={() => setSearch('')}
              />
            </ToolbarItem>
            <ToolbarItem>
              <FormSelect
                value={filterTarget}
                onChange={(_e, v) => setFilterTarget(v)}
                aria-label="Filter by Mirror Target"
                style={{ minWidth: 220 }}
              >
                <FormSelectOption value={allTargets} label="All targets" />
                <FormSelectOption value={unboundTarget} label="Unbound" />
                {targetKeys.map((key) => (
                  <FormSelectOption key={key} value={key} label={key} />
                ))}
              </FormSelect>
            </ToolbarItem>
            <ToolbarItem className="mirror-toolbar-pagination" variant="pagination">
              <span className="mirror-toolbar-count">
                {filtered.length} of {rows.length}
              </span>
            </ToolbarItem>
          </ToolbarContent>
        </Toolbar>

        {filtered.length === 0 ? (
          <EmptyState variant={EmptyStateVariant.lg}>
            <Title headingLevel="h2">
              {rows.length === 0 ? 'No ImageSets found' : 'No results match filter'}
            </Title>
            <EmptyStateBody>
              {rows.length === 0
                ? <>Create an ImageSet and add its name to a Mirror Target's <code>spec.imageSets</code>.
                    {consoleResourcesAvailable && <> <Link to={`/k8s/all-namespaces/${imageSetKind}`}>Manage ImageSet resources</Link>.</>}</>
                : 'Clear the filter to see all ImageSets.'}
            </EmptyStateBody>
          </EmptyState>
        ) : (
          <Table aria-label="ImageSets" variant="compact">
            <Thead>
              <Tr>
                <Th>Name</Th>
                <Th>Mirror Target</Th>
                <Th>Status</Th>
                <Th style={{ minWidth: 220 }}>Progress</Th>
              </Tr>
            </Thead>
            <Tbody>
              {filtered.map((is) => {
                const status = computeStatus(is.total, is.mirrored, is.pending, is.failed);
                return (
                  <Tr key={`${is.namespace}/${is.targetName ?? ''}/${is.name}`}>
                    <Td dataLabel="Name">
                      {is.targetName && is.found
                        ? <Link to={`/oc-mirror/targets/${is.targetName}/imagesets/${is.name}`} className="mirror-link-strong">{is.name}</Link>
                        : consoleResourcesAvailable
                          ? <Link to={`/k8s/ns/${is.namespace}/${imageSetKind}/${is.name}`} className="mirror-link-strong">{is.name}</Link>
                          : is.name}
                      <div className="mirror-sub-text">{is.namespace}</div>
                    </Td>
                    <Td dataLabel="Mirror Target">
                      {is.targetName ? <Link to={`/oc-mirror/targets/${is.targetName}`}>
                        <Label isCompact color="grey">{is.targetName}</Label>
                      </Link> : 'Not attached'}
                    </Td>
                    <Td dataLabel="Status">
                      {!is.targetName ? <Label color="grey">Unbound</Label>
                        : is.awaitingReconcile ? <Label color="blue">Awaiting reconciliation</Label>
                        : !is.found ? <Label color="red">ImageSet not found</Label>
                        : <StatusPill status={status} />}
                    </Td>
                    <Td dataLabel="Progress">
                      {is.targetName && !is.awaitingReconcile && is.found
                        ? <ProgressBar total={is.total} mirrored={is.mirrored} pending={is.pending} failed={is.failed} />
                        : 'Not available'}
                    </Td>
                  </Tr>
                );
              })}
            </Tbody>
          </Table>
        )}
      </>}
      <CreateImageSetModal
        isOpen={createOpen}
        defaultNamespace={defaultNamespace}
        onClose={() => setCreateOpen(false)}
        onCreated={handleCreated}
      />
    </PageSection>
  );
};
