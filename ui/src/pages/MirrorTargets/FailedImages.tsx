import React, { useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Flex,
  FlexItem,
  Label,
  TextInput,
  Spinner,
  Title,

} from '@patternfly/react-core';
import { Table, Thead, Tr, Th, Tbody, Td } from '@patternfly/react-table';
import { Link, useParams } from '@router';
import { getImageQueue } from '../../api/client';
import type { ImageQueuePage } from '../../api/types';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

interface FailedImagesProps {
  crossTarget?: boolean;
}

export const FailedImages: React.FC<FailedImagesProps> = ({ crossTarget }) => {
  const params = useParams<{ name: string }>();
  const name =
    params.name ||
    (!crossTarget ? window.location.pathname.match(/\/oc-mirror\/targets\/([^/]+)/)?.[1] : undefined);

  const [query, setQuery] = useState(window.location.search);
  const [page, setPage] = useState<ImageQueuePage | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  const filters = new URLSearchParams(query);
  const offset = Number(filters.get('offset')) || 0;
  const limit = 50;
  const change = (key: string, value: string) => {
    const next = new URLSearchParams(window.location.search);
    if (value) next.set(key, value); else next.delete(key);
    if (key !== 'offset') next.delete('offset');
    const url = new URL(window.location.href);
    url.search = next.toString();
    window.history.replaceState(window.history.state, '', url);
    setQuery(url.search);
  };
  useEffect(() => {
    const update = () => setQuery(window.location.search);
    window.addEventListener('popstate', update);
    return () => window.removeEventListener('popstate', update);
  }, []);
  useEffect(() => {
    let active = true;
    const params = new URLSearchParams(query);
    if (name && !crossTarget) params.set('target', name);
    params.set('limit', String(limit));
    setLoading(true);
    setError('');
    const timer = setTimeout(() => {
      getImageQueue(params).then((value) => { if (active) setPage(value); })
        .catch((e: Error) => { if (active) { setError(e.message); setPage(null); } })
        .finally(() => { if (active) setLoading(false); });
    }, 180);
    return () => { active = false; clearTimeout(timer); };
  }, [name, crossTarget, query, revision]);
  const rows = page?.rows ?? [];
  return (
    <PageSection>
      {!crossTarget && name && (
        <div style={{ marginBottom: 'var(--pf-v6-global--spacer--sm)' }}>
          <Link to={`/oc-mirror/targets/${name}`}>← Back to {name}</Link>
        </div>
      )}

      <Flex
        alignItems={{ default: 'alignItemsFlexStart' }}
        gap={{ default: 'gapMd' }}
        style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}
      >
        <FlexItem grow={{ default: 'grow' }}>
          <div>
            <Title headingLevel="h1">
              {crossTarget ? 'Pending & Failed Images' : `Pending & Failed Images — ${name}`}
            </Title>
            <p>
              Pending and failed images, including permanently failed images.
              Failed images can be retried with Recollect on their ImageSet; pending work and retries resume automatically.
              Refresh updates this list only.
            </p>
          </div>
        </FlexItem>
        <FlexItem>
          <Button variant="secondary" onClick={() => setRevision((n) => n + 1)} isDisabled={loading}>
            Refresh
          </Button>
        </FlexItem>
      </Flex>

      <Flex style={{ marginBlock: 16 }}>
        {crossTarget && <FlexItem><TextInput aria-label="Filter by target" placeholder="Target name" value={filters.get('target') ?? ''} onChange={(_e,v) => change('target',v)} /></FlexItem>}
        <FlexItem><TextInput aria-label="Filter by ImageSet" placeholder="ImageSet name" value={filters.get('imageSet') ?? ''} onChange={(_e,v) => change('imageSet',v)} /></FlexItem>
        <FlexItem><select aria-label="Filter by image state" value={filters.get('state') ?? ''} onChange={(e) => change('state',e.target.value)}>
          <option value="">All states</option><option value="queued">Queued</option><option value="retry">Retry scheduled</option><option value="permanent">Permanently failed</option>
        </select></FlexItem>
        <FlexItem><TextInput aria-label="Search image or error" placeholder="Image or error" value={filters.get('q') ?? ''} onChange={(_e,v) => change('q',v)} /></FlexItem>
      </Flex>
      {error && <Alert variant="danger" isInline title="Failed to load pending and failed images">{error}</Alert>}
      {!!page?.unavailable.length && <Alert variant="warning" isInline title="Some image data could not be loaded">{page.unavailable.join(', ')}</Alert>}
      {loading && <Spinner size="sm" />}
      {!loading && page && <p>
        {rows.length ? `${offset + 1}–${offset + rows.length} of ${page.total}` : page.unavailable.length ? 'Results incomplete' : 'No images match these filters.'}
        {' '}<Button variant="link" isDisabled={offset === 0} onClick={() => change('offset',String(Math.max(0,offset-limit)))}>Previous</Button>
        <Button variant="link" isDisabled={offset+limit >= page.total} onClick={() => change('offset',String(offset+limit))}>Next</Button>
      </p>}
      {!loading && rows.length > 0 && (
        <Table aria-label="Pending & Failed Images" variant="compact">
          <Thead>
            <Tr>
              <Th>Status</Th>
              <Th>Destination image</Th>
              <Th>ImageSet</Th>
              {crossTarget && <Th>Mirror Target</Th>}
              <Th>Error</Th>
              <Th>Retries</Th>
            </Tr>
          </Thead>
          <Tbody>
            {rows.map((f, i) => (
              <Tr key={i}>
                <Td dataLabel="Status">
                  <Label isCompact color={f.queueState === 'permanent' ? 'red' : 'orange'}>
                    {f.queueState === 'permanent' ? 'Permanently failed' : f.queueState === 'retry' ? 'Retry scheduled' : 'Queued'}
                  </Label>
                </Td>
                <Td dataLabel="Destination image">
                  <code className="mirror-mono" style={{ fontSize: 11, wordBreak: 'break-all' }}>
                    {f.destination}
                  </code>
                  <div className="mirror-sub-text">from {f.source}</div>
                </Td>
                <Td dataLabel="ImageSet">
                  <Link to={`/oc-mirror/targets/${encodeURIComponent(f.target)}/imagesets/${encodeURIComponent(f.imageSet)}`}>{f.imageSet}</Link>
                </Td>
                {crossTarget && (
                  <Td dataLabel="Mirror Target">
                    {f.target ? (
                      <Link to={`/oc-mirror/targets/${f.target}`}>{f.target}</Link>
                    ) : '—'}
                  </Td>
                )}
                <Td dataLabel="Error" className="mirror-error-cell">
                  {f.lastError || '—'}
                </Td>
                <Td dataLabel="Retries" className="mirror-toolbar-count">
                  {f.retryCount ?? 0}
                  {f.nextRetryAt && (
                    <div className="mirror-sub-text">next {new Date(f.nextRetryAt).toLocaleString()}</div>
                  )}
                </Td>
              </Tr>
            ))}
          </Tbody>
        </Table>
      )}
    </PageSection>
  );
};
