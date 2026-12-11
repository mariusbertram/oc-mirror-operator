import React, { useCallback, useEffect, useMemo, useState } from 'react';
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
  Flex,
  FlexItem,
  Form,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  Label,
  Spinner,
  Switch,
  Tab,
  Tabs,
  TabTitleText,
  TextArea,
  TextInput,
  Title,
} from '@patternfly/react-core';
import { Table, Thead, Tr, Th, Tbody, Td } from '@patternfly/react-table';
import { DatabaseIcon } from '@patternfly/react-icons';
import { Link, useParams } from '@router';
import { ConfirmationModal } from '@compat';
import { getTarget, listImageSets, triggerRecollect, detachImageSet, getApiUrl, getMirrorTargetSpec, patchMirrorTargetSpec } from '../../api/client';
import type { ImageSetInventoryRow, TargetDetail, MirrorTargetSpecWire } from '../../api/types';
import { StatusPill, computeStatus } from '../../components/StatusPill';
import { ProgressBar } from '../../components/ProgressBar';
import { ResourcesView } from '../../components/ResourcesView';
import { AttachImageSetModal } from '../../components/AttachImageSetModal';
import { TargetNetworkingSection } from './TargetNetworkingSection';
import { TargetSchedulingSection } from './TargetSchedulingSection';
import { TargetCleanupSection } from './TargetCleanupSection';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

export const MirrorTargetDetail: React.FC = () => {
  const params = useParams<{ name: string }>();
  const name =
    params.name ||
    window.location.pathname.match(/\/oc-mirror\/targets\/([^/]+)/)?.[1];

  const [target, setTarget] = useState<TargetDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [actionSuccess, setActionSuccess] = useState<string | null>(null);
  const [activeTab, setActiveTab] = useState<string | number>('overview');
  const [detachCandidate, setDetachCandidate] = useState<string | null>(null);
  const [detaching, setDetaching] = useState(false);
  const [detachError, setDetachError] = useState<string | null>(null);
  const [attachOpen, setAttachOpen] = useState(false);
  const [inventory, setInventory] = useState<ImageSetInventoryRow[]>([]);
  const [inventoryLoading, setInventoryLoading] = useState(false);
  const [inventoryError, setInventoryError] = useState<string | null>(null);

  const loadInventory = useCallback(() => {
    setInventoryLoading(true);
    setInventoryError(null);
    listImageSets()
      .then(setInventory)
      .catch((e: Error) => setInventoryError(e.message))
      .finally(() => setInventoryLoading(false));
  }, []);

  const load = useCallback(() => {
    if (!name) return;
    setLoading(true);
    getTarget(name)
      .then((value) => { setTarget(value); setError(null); })
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  }, [name]);

  // Poll more frequently while images are still being mirrored (pending > 0)
  // so completed workers are visible quickly; slow down when the target is idle.
  const pollInterval = target && target.pendingImages > 0 ? 5_000 : 30_000;

  useEffect(() => {
    load();
    const interval = setInterval(load, pollInterval);
    return () => clearInterval(interval);
  }, [load, pollInterval]);

  useEffect(() => {
    if (activeTab === 'imagesets' || attachOpen || detachCandidate !== null) {
      loadInventory();
    }
  }, [activeTab, attachOpen, detachCandidate, loadInventory]);

  // Map ImageSet name -> other MirrorTarget names in the same namespace that also reference it.
  const sharedTargetsByImageSet = useMemo(() => {
    const map = new Map<string, string[]>();
    if (!target) return map;
    for (const row of inventory) {
      if (row.namespace !== target.namespace || !row.targetName || row.targetName === target.name) continue;
      const list = map.get(row.name) ?? [];
      if (!list.includes(row.targetName)) {
        list.push(row.targetName);
      }
      map.set(row.name, list);
    }
    for (const list of map.values()) {
      list.sort();
    }
    return map;
  }, [inventory, target]);

  const handleAttached = (imageSetName: string, sharedWith: string[]) => {
    setAttachOpen(false);
    setActionError(null);
    setActionSuccess(
      sharedWith.length > 0
        ? `Attached shared ImageSet "${imageSetName}" (also referenced by ${sharedWith.join(', ')}) to "${target?.name ?? name}".`
        : `Attached ImageSet "${imageSetName}" to "${target?.name ?? name}".`,
    );
    load();
    loadInventory();
  };

  const handleRecollect = async (namespace: string, isName: string) => {
    setActionError(null);
    setActionSuccess(null);
    try {
      await triggerRecollect(namespace, isName);
      setActionSuccess(`Recollect requested for ImageSet "${isName}". Failed images will be retried; already mirrored images will not be force-transferred.`);
    } catch (e: unknown) {
      setActionError(`Failed to recollect ImageSet "${isName}": ${e instanceof Error ? e.message : String(e)}`);
    }
  };

  const closeDetach = () => {
    if (!detaching) {
      setDetachCandidate(null);
      setDetachError(null);
    }
  };

  const confirmDetach = async () => {
    if (!detachCandidate || !target || target.name !== name || detaching) return;
    setDetaching(true);
    setDetachError(null);
    setActionError(null);
    setActionSuccess(null);
    try {
      await detachImageSet(target.namespace, target.name, detachCandidate);
      setActionSuccess(`ImageSet "${detachCandidate}" detached from "${target.name}". The ImageSet was not deleted.`);
      setDetachCandidate(null);
      load();
    } catch (e: unknown) {
      setDetachError(e instanceof Error ? e.message : String(e));
    } finally {
      setDetaching(false);
    }
  };

  if (loading && !target) {
    return <PageSection><Spinner /></PageSection>;
  }

  if (error && !target) {
    return (
      <PageSection>
        <Alert variant="danger" title="Failed to load Mirror Target" isInline>{error}</Alert>
        <Button variant="link" onClick={load}>Try again</Button>
      </PageSection>
    );
  }

  if (!target) return null;

  const overallStatus = computeStatus(target.totalImages, target.mirroredImages, target.pendingImages, target.failedImages);

  return (
    <>
      <PageSection>
        <Breadcrumb style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
          <BreadcrumbItem><Link to="/oc-mirror/targets">Mirror Targets</Link></BreadcrumbItem>
          <BreadcrumbItem isActive>{name}</BreadcrumbItem>
        </Breadcrumb>

        <Flex alignItems={{ default: 'alignItemsCenter' }} style={{ rowGap: 'var(--pf-v6-global--spacer--sm)' }}>
          <FlexItem>
            <Title headingLevel="h1">{target.name}</Title>
          </FlexItem>
          <FlexItem>
            <code className="mirror-mono mirror-registry-label">{target.registry}</code>
          </FlexItem>
          <FlexItem align={{ default: 'alignRight' }}>
            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
              <FlexItem><StatusPill status={overallStatus} /></FlexItem>
              <FlexItem>
                <Button variant="secondary" size="sm" onClick={load} isDisabled={loading}>
                  Refresh
                </Button>
              </FlexItem>
            </Flex>
          </FlexItem>
        </Flex>
        {error && <Alert variant="warning" title="Refresh failed; showing the last loaded data" isInline>{error}</Alert>}
        {actionError && (
          <Alert variant="danger" title="Action failed" isInline style={{ marginTop: 12 }}>
            {actionError}
          </Alert>
        )}
        {actionSuccess && (
          <Alert variant="success" title="Action completed" isInline style={{ marginTop: 12 }}>
            {actionSuccess}
          </Alert>
        )}
      </PageSection>

      <PageSection padding={{ default: 'noPadding' }}>
        <Tabs
          activeKey={activeTab}
          onSelect={(_e, k) => setActiveTab(k)}
          style={{ paddingLeft: 24 }}
        >
          <Tab eventKey="overview" title={<TabTitleText>Overview</TabTitleText>} />
          <Tab eventKey="imagesets" title={<TabTitleText>ImageSets ({target.imageSets.length})</TabTitleText>} />
          <Tab eventKey="resources" title={<TabTitleText>Resources</TabTitleText>} />
          <Tab eventKey="catalogs" title={<TabTitleText>Catalogs</TabTitleText>} />
          <Tab eventKey="settings" title={<TabTitleText>Settings</TabTitleText>} />
          <Tab eventKey="conditions" title={<TabTitleText>Conditions</TabTitleText>} />
        </Tabs>
      </PageSection>

      <PageSection>
        {activeTab === 'overview' && (
          <OverviewTab target={target} />
        )}
        {activeTab === 'imagesets' && (
          <ImageSetsTab
            target={target}
            sharedTargetsByImageSet={sharedTargetsByImageSet}
            onAttach={() => setAttachOpen(true)}
            onRecollect={handleRecollect}
            onDetach={setDetachCandidate}
          />
        )}
        {activeTab === 'resources' && (
          <ResourcesTab target={target} />
        )}
        {activeTab === 'catalogs' && (
          <CatalogsTab target={target} />
        )}
        {activeTab === 'settings' && (
          <SettingsTab target={target} onReloadTarget={load} />
        )}
        {activeTab === 'conditions' && (
          <ConditionsTab target={target} />
        )}
      </PageSection>

      <ConfirmationModal
        isOpen={detachCandidate !== null}
        onClose={closeDetach}
        title="Detach ImageSet from this target?"
        footer={
          <div className="mirror-modal-actions">
            <Button variant="danger" onClick={confirmDetach} isLoading={detaching} isDisabled={detaching}>Detach ImageSet</Button>
            <Button variant="link" onClick={closeDetach} isDisabled={detaching}>Cancel</Button>
          </div>
        }
      >
        <p>
          Detach <strong>{detachCandidate}</strong> from <strong>{target.name}</strong>?
          The ImageSet and its references from other targets will remain.
        </p>
        {detachCandidate && (sharedTargetsByImageSet.get(detachCandidate)?.length ?? 0) > 0 && (
          <Alert variant="info" title="Shared ImageSet" isInline style={{ marginBottom: 12 }}>
            <strong>{detachCandidate}</strong> is also attached to{' '}
            <strong>{sharedTargetsByImageSet.get(detachCandidate)?.join(', ')}</strong>.
            Detaching from <strong>{target.name}</strong> will not modify or remove those other bindings.
          </Alert>
        )}
        <p>{target.deleteOnDetach
          ? 'This target has cleanup set to Delete. Images no longer needed by this target may be removed from its registry.'
          : 'This target is not configured to delete registry images on detach.'}</p>
        {detachError && <Alert variant="danger" title="Could not detach the ImageSet" isInline>{detachError}</Alert>}
      </ConfirmationModal>

      <AttachImageSetModal
        isOpen={attachOpen}
        target={target}
        inventory={inventory}
        inventoryLoading={inventoryLoading}
        inventoryError={inventoryError}
        onClose={() => setAttachOpen(false)}
        onAttached={handleAttached}
      />
    </>
  );
};

const StatBox: React.FC<{ label: string; value: number; color?: string }> = ({ label, value, color }) => (
  <div>
    <div className="mirror-stat-label">{label}</div>
    <div className="mirror-stat-value" style={color ? { color } : undefined}>
      {value.toLocaleString()}
    </div>
  </div>
);

const OverviewTab: React.FC<{ target: TargetDetail }> = ({ target }) => (
  <div className="mirror-overview-grid">
    <Card>
      <CardTitle>Mirror progress</CardTitle>
      <CardBody>
        <ProgressBar
          total={target.totalImages}
          mirrored={target.mirroredImages}
          pending={target.pendingImages}
          failed={target.failedImages}
        />
        <div className="mirror-stat-grid">
          <StatBox label="Total"    value={target.totalImages} />
          <StatBox label="Mirrored" value={target.mirroredImages} color="var(--pf-v6-global--success-color--100)" />
          <StatBox label="Pending"  value={target.pendingImages}  color="var(--pf-v6-global--warning-color--100)" />
          <StatBox label="Failed"   value={target.failedImages}   color="var(--pf-v6-global--danger-color--100)"  />
        </div>
      </CardBody>
    </Card>

    <Card>
      <CardTitle>Configuration</CardTitle>
      <CardBody>
        <DescriptionList isCompact>
          <DescriptionListGroup>
            <DescriptionListTerm>Namespace</DescriptionListTerm>
            <DescriptionListDescription>{target.namespace}</DescriptionListDescription>
          </DescriptionListGroup>
          <DescriptionListGroup>
            <DescriptionListTerm>Registry</DescriptionListTerm>
            <DescriptionListDescription>
              <code className="mirror-mono">{target.registry}</code>
            </DescriptionListDescription>
          </DescriptionListGroup>
          <DescriptionListGroup>
            <DescriptionListTerm>ImageSets</DescriptionListTerm>
            <DescriptionListDescription>{target.imageSets.length} configured</DescriptionListDescription>
          </DescriptionListGroup>
        </DescriptionList>
      </CardBody>
    </Card>

    {(target.resources.length > 0 || (target.resourceDiagnostics?.length ?? 0) > 0) && (
      <Card className="mirror-overview-full">
        <CardTitle>Resources</CardTitle>
        <CardBody>
          <ResourcesView resources={target.resources} diagnostics={target.resourceDiagnostics} />
        </CardBody>
      </Card>
    )}
  </div>
);

const ImageSetsTab: React.FC<{
  target: TargetDetail;
  sharedTargetsByImageSet: Map<string, string[]>;
  onAttach: () => void;
  onRecollect: (ns: string, name: string) => void;
  onDetach: (name: string) => void;
}> = ({ target, sharedTargetsByImageSet, onAttach, onRecollect, onDetach }) => (
  <Card>
    <CardHeader
      actions={{
        actions: (
          <Button variant="primary" size="sm" onClick={onAttach}>
            Attach ImageSet
          </Button>
        ),
      }}
    >
      <CardTitle>ImageSets ({target.imageSets.length})</CardTitle>
    </CardHeader>
    <CardBody>
      <p>Bindings belong to this Mirror Target. An ImageSet can be shared by other targets.</p>
      {getApiUrl('') && (
        <Link to={`/k8s/ns/${target.namespace}/mirror.openshift.io~v1alpha1~MirrorTarget/${target.name}/yaml`}>
          Edit ImageSet bindings in resource YAML
        </Link>
      )}
    </CardBody>
    <CardBody style={{ padding: 0 }}>
      {target.imageSets.length === 0 ? (
        <div className="mirror-empty-body">No ImageSets configured.</div>
      ) : (
        <Table aria-label="ImageSets" variant="compact">
          <Thead>
            <Tr>
              <Th>Name</Th>
              <Th>Status</Th>
              <Th style={{ minWidth: 220 }}>Progress</Th>
              <Th>Actions</Th>
            </Tr>
          </Thead>
          <Tbody>
            {target.imageSets.map((is) => {
              const status = computeStatus(is.total, is.mirrored, is.pending, is.failed);
              const sharedWith = sharedTargetsByImageSet.get(is.name) ?? [];
              return (
                <Tr key={is.name}>
                  <Td dataLabel="Name">
                    {is.found ? <Link to={`/oc-mirror/targets/${target.name}/imagesets/${is.name}`} className="mirror-link-strong">
                      {is.name}
                    </Link> : is.name}
                    {sharedWith.length > 0 && (
                      <div style={{ marginTop: 4 }}>
                        <Label isCompact color="blue">Shared with {sharedWith.join(', ')}</Label>
                      </div>
                    )}
                  </Td>
                  <Td dataLabel="Status">
                    {is.awaitingReconcile ? <Label color="blue">Awaiting reconciliation</Label> : !is.found ? <Label color="red">ImageSet not found</Label> : <StatusPill status={status} />}
                  </Td>
                  <Td dataLabel="Progress">
                    <ProgressBar total={is.total} mirrored={is.mirrored} pending={is.pending} failed={is.failed} />
                  </Td>
                  <Td dataLabel="Actions">
                    <Flex gap={{ default: 'gapSm' }} flexWrap={{ default: 'nowrap' }}>
                      <FlexItem>
                        <Button variant="secondary" size="sm" onClick={() => onRecollect(target.namespace, is.name)} isDisabled={!is.found}>
                          Recollect
                        </Button>
                      </FlexItem>
                      {is.catalogs.length > 0 && (
                        <FlexItem>
                          <Link to={`/oc-mirror/targets/${target.name}/namespaces/${target.namespace}/imagesets/${is.name}/catalogs/${is.catalogs[0]}`}>
                            <Button variant="link" size="sm" isInline>Browse catalog</Button>
                          </Link>
                        </FlexItem>
                      )}
                      <FlexItem>
                        <Button
                          variant="link"
                          size="sm"
                          isDanger
                          isInline
                          onClick={() => onDetach(is.name)}
                        >
                          Detach from target
                        </Button>
                      </FlexItem>
                    </Flex>
                  </Td>
                </Tr>
              );
            })}
          </Tbody>
        </Table>
      )}
    </CardBody>
  </Card>
);

const ResourcesTab: React.FC<{ target: TargetDetail }> = ({ target }) => {
  const allResources = [
    ...target.resources,
    ...target.imageSets.flatMap((is) =>
      is.resources.filter((ir) => !target.resources.some((tr) => tr.url === ir.url)),
    ),
  ];
  return <ResourcesView resources={allResources} diagnostics={target.resourceDiagnostics} />;
};

const CatalogsTab: React.FC<{ target: TargetDetail }> = ({ target }) => {
  if (target.catalogs.length === 0) {
    return <div className="mirror-empty-body">No operator catalogs tracked by this Mirror Target.</div>;
  }

  const allResources = [
    ...target.resources,
    ...target.imageSets.flatMap((is) => is.resources),
  ];

  return (
    <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
      {target.catalogs.map((c) => {
        // Prefer the first ImageSet that actually references this catalog;
        // fall back to the first ImageSet in the target if the mapping is missing.
        const ownerISName = c.imageSets.length > 0 ? c.imageSets[0] : target.imageSets[0]?.name;
        const browseUrl = ownerISName
          ? `/oc-mirror/targets/${target.name}/namespaces/${target.namespace}/imagesets/${ownerISName}/catalogs/${c.slug}`
          : null;

        const catalogResources = allResources.filter((r) =>
          r.name.toLowerCase().includes(c.slug.toLowerCase()),
        );

        return (
          <FlexItem key={c.slug}>
            <Card>
              <CardHeader
                actions={{
                  actions: browseUrl ? (
                    <Link to={browseUrl}>
                      <Button variant="primary" size="sm">Browse packages</Button>
                    </Link>
                  ) : undefined,
                }}
              >
                <CardTitle>
                  <Flex alignItems={{ default: 'alignItemsCenter' }} gap={{ default: 'gapSm' }}>
                    <FlexItem><DatabaseIcon /></FlexItem>
                    <FlexItem>
                      <Title headingLevel="h3">{c.slug}</Title>
                    </FlexItem>
                  </Flex>
                </CardTitle>
              </CardHeader>
              <CardBody>
                {(c.source || c.targetImage) && (
                  <DescriptionList isCompact isHorizontal style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
                    {c.source && (
                      <DescriptionListGroup>
                        <DescriptionListTerm>Source</DescriptionListTerm>
                        <DescriptionListDescription>
                          <code className="mirror-mono">{c.source}</code>
                        </DescriptionListDescription>
                      </DescriptionListGroup>
                    )}
                    {c.targetImage && (
                      <DescriptionListGroup>
                        <DescriptionListTerm>Mirror image</DescriptionListTerm>
                        <DescriptionListDescription>
                          <code className="mirror-mono">{c.targetImage}</code>
                        </DescriptionListDescription>
                      </DescriptionListGroup>
                    )}
                  </DescriptionList>
                )}

                {catalogResources.length > 0 && (
                  <>
                    <h4 style={{ marginBottom: 'var(--pf-v6-global--spacer--sm)' }}>
                      Generated resources
                    </h4>
                    <ResourcesView resources={catalogResources} />
                  </>
                )}
              </CardBody>
            </Card>
          </FlexItem>
        );
      })}
    </Flex>
  );
};

const ConditionsTab: React.FC<{ target: TargetDetail }> = ({ target }) => {
  if (target.conditions.length === 0) {
    return <div className="mirror-empty-body">No conditions reported.</div>;
  }

  return (
    <Card>
      <CardTitle>Conditions</CardTitle>
      <CardBody style={{ padding: 0 }}>
        <Table aria-label="Conditions" variant="compact">
          <Thead>
            <Tr><Th>Type</Th><Th>Status</Th><Th>Reason</Th><Th>Message</Th></Tr>
          </Thead>
          <Tbody>
            {target.conditions.map((c) => (
              <Tr key={c.type}>
                <Td dataLabel="Type"><strong>{c.type}</strong></Td>
                <Td dataLabel="Status">
                  <Label
                    isCompact
                    color={c.status === 'True' ? 'green' : 'red'}
                  >
                    {c.status}
                  </Label>
                </Td>
                <Td dataLabel="Reason"><code className="mirror-mono">{c.reason}</code></Td>
                <Td dataLabel="Message">{c.message}</Td>
              </Tr>
            ))}
          </Tbody>
        </Table>
      </CardBody>
    </Card>
  );
};

const emptyMirrorTargetSpec: MirrorTargetSpecWire = { registry: '', insecure: false };

type SpecSection = 'core' | 'networking' | 'storage' | 'manager' | 'worker';

const SettingsTab: React.FC<{ target: TargetDetail; onReloadTarget: () => void }> = ({ target, onReloadTarget }) => {
  const [persistedSpec, setPersistedSpec] = useState<MirrorTargetSpecWire>(emptyMirrorTargetSpec);
  const [spec, setSpec] = useState<MirrorTargetSpecWire>(emptyMirrorTargetSpec);
  const [scannerMode, setScannerMode] = useState('disabled');
  const [scannerVersion, setScannerVersion] = useState('');
  const [scannerVersions, setScannerVersions] = useState('');
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  const applyCoreToForm = useCallback((value: MirrorTargetSpecWire) => {
    setSpec(value);
    const db = value.acsScannerDB;
    setScannerMode(!db ? 'disabled' : db.version || db.versions?.length ? 'v4' : 'legacy');
    setScannerVersion(db?.version ?? '');
    setScannerVersions((db?.versions ?? []).join('\n'));
  }, []);

  const loadSpec = useCallback(() => {
    setLoading(true);
    setError(null);
    getMirrorTargetSpec(target.namespace, target.name)
      .then((value) => {
        setPersistedSpec(value);
        applyCoreToForm(value);
        setLoaded(true);
      })
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  }, [target.namespace, target.name, applyCoreToForm]);

  const refreshSection = useCallback((section: SpecSection) => {
    getMirrorTargetSpec(target.namespace, target.name)
      .then((value) => {
        setPersistedSpec((prev) => {
          switch (section) {
            case 'core':
              return {
                ...prev,
                registry: value.registry,
                insecure: value.insecure,
                authSecret: value.authSecret,
                concurrency: value.concurrency,
                batchSize: value.batchSize,
                pollInterval: value.pollInterval,
                checkExistInterval: value.checkExistInterval,
                acsScannerDB: value.acsScannerDB,
                defaults: value.defaults,
              };
            case 'networking':
              return {
                ...prev,
                expose: value.expose,
                proxy: value.proxy,
                caBundle: value.caBundle,
                defaults: value.defaults,
              };
            case 'storage':
              return {
                ...prev,
                workerStorage: value.workerStorage,
                maxRetries: value.maxRetries,
                defaults: value.defaults,
              };
            case 'manager':
              return { ...prev, manager: value.manager };
            case 'worker':
              return { ...prev, worker: value.worker };
          }
        });
        if (section === 'core') {
          applyCoreToForm(value);
        }
      })
      .catch(() => {
        // Keep current local state if background refresh fails after a successful PATCH.
      });
  }, [target.namespace, target.name, applyCoreToForm]);

  useEffect(() => {
    setLoaded(false);
    loadSpec();
  }, [loadSpec]);

  const versions = scannerVersions.split('\n').map((v) => v.trim()).filter(Boolean);
  const primary = scannerVersion.trim();
  const effective = Array.from(new Set([primary, ...versions].filter(Boolean)));
  const invalid = scannerMode === 'v4' && (effective.length === 0 || versions.length > 10 ||
    versions.length !== new Set(versions).size || effective.some((v) => v.length > 128 ||
      !/^[0-9]+\.[0-9]+(\.[0-9]+)?(-[A-Za-z0-9_.-]+)?$/.test(v)));
  const registryPrefix = spec.registry.trim().replace(/\/+$/, '');
  const previewTags = scannerMode === 'legacy' ? ['latest'] : scannerMode === 'v4' && !invalid ? effective : [];

  const resetCore = () => {
    applyCoreToForm(persistedSpec);
    setError(null);
    setSuccess(null);
  };

  const save = async () => {
    setSaving(true);
    setError(null);
    setSuccess(null);
    try {
      const scanner = scannerMode === 'disabled' ? null : scannerMode === 'legacy' ? {} : {
        ...(primary && { version: primary }), ...(versions.length > 0 && { versions }),
      };
      await patchMirrorTargetSpec(target.namespace, target.name, {
        registry: spec.registry,
        insecure: spec.insecure,
        authSecret: spec.authSecret?.trim() ? spec.authSecret.trim() : null,
        concurrency: spec.concurrency ?? null,
        batchSize: spec.batchSize ?? null,
        pollInterval: spec.pollInterval?.trim() ? spec.pollInterval.trim() : null,
        checkExistInterval: spec.checkExistInterval?.trim() ? spec.checkExistInterval.trim() : null,
        acsScannerDB: scanner,
      });
      setSuccess('Registry and mirroring settings saved.');
      refreshSection('core');
      onReloadTarget();
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  if (loading && !loaded) return <Spinner size="md" />;

  return (
    <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
      <FlexItem>
        <Card>
          <CardTitle>Registry, Polling &amp; Concurrency</CardTitle>
          <CardBody>
            {error && (
              <Alert variant="danger" title="Failed to load or save settings" isInline style={{ marginBottom: 16 }}>
                {error}
              </Alert>
            )}
            {success && (
              <Alert variant="success" title={success} isInline style={{ marginBottom: 16 }} />
            )}
            <DescriptionList isCompact>
              <DescriptionListGroup>
                <DescriptionListTerm>Registry</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Registry"
                    value={spec.registry}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, registry: v }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Insecure</DescriptionListTerm>
                <DescriptionListDescription>
                  <Switch
                    aria-label="Insecure"
                    isChecked={spec.insecure}
                    onChange={(_e, checked) => setSpec((s) => ({ ...s, insecure: checked }))}
                    label="Allow non-TLS / self-signed connections to the target registry"
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Auth secret</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Auth secret"
                    placeholder="(none)"
                    value={spec.authSecret ?? ''}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, authSecret: v }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Concurrency</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Concurrency"
                    type="number"
                    placeholder={`${persistedSpec.defaults?.defaultConcurrency ?? 20} (default)`}
                    value={spec.concurrency ?? ''}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, concurrency: v === '' ? undefined : Number(v) }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Batch size</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Batch size"
                    type="number"
                    placeholder={`${persistedSpec.defaults?.defaultBatchSize ?? 10} (default)`}
                    value={spec.batchSize ?? ''}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, batchSize: v === '' ? undefined : Number(v) }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Poll interval</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Poll interval"
                    placeholder={`${persistedSpec.defaults?.defaultPollInterval ?? '24h'} (default); 0 disables polling`}
                    value={spec.pollInterval ?? ''}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, pollInterval: v }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>Check-exist interval</DescriptionListTerm>
                <DescriptionListDescription>
                  <TextInput
                    aria-label="Check-exist interval"
                    placeholder={`${persistedSpec.defaults?.defaultCheckExistInterval ?? '6h'} (default)`}
                    value={spec.checkExistInterval ?? ''}
                    onChange={(_e, v) => setSpec((s) => ({ ...s, checkExistInterval: v }))}
                  />
                </DescriptionListDescription>
              </DescriptionListGroup>
              <DescriptionListGroup>
                <DescriptionListTerm>RHACS Scanner database</DescriptionListTerm>
                <DescriptionListDescription>
                  <FormSelect
                    aria-label="RHACS Scanner database"
                    value={scannerMode}
                    onChange={(_e, v) => setScannerMode(v)}
                  >
                    <FormSelectOption value="disabled" label="Disabled" />
                    <FormSelectOption value="legacy" label="Legacy StackRox Scanner" />
                    <FormSelectOption value="v4" label="Scanner V4" />
                  </FormSelect>
                  {scannerMode === 'v4' && (
                    <Form onSubmit={(e) => e.preventDefault()} style={{ marginTop: 12 }}>
                      <FormGroup label="Primary version" fieldId="scanner-primary-version">
                        <TextInput
                          id="scanner-primary-version"
                          aria-label="Primary scanner version"
                          placeholder="4.11.0"
                          value={scannerVersion}
                          onChange={(_e, v) => setScannerVersion(v)}
                          validated={invalid ? 'error' : 'default'}
                        />
                      </FormGroup>
                      <FormGroup label="Additional versions (one per line, up to 10)" fieldId="scanner-additional-versions">
                        <TextArea
                          id="scanner-additional-versions"
                          aria-label="Additional scanner versions"
                          value={scannerVersions}
                          onChange={(_e, v) => setScannerVersions(v)}
                          resizeOrientation="vertical"
                          validated={invalid ? 'error' : 'default'}
                        />
                        {invalid && (
                          <FormHelperText>
                            <HelperText isLiveRegion>
                              <HelperTextItem variant="error">
                                Enter a supported version, such as 4.11.0. Use distinct entries in the additional list.
                              </HelperTextItem>
                            </HelperText>
                          </FormHelperText>
                        )}
                      </FormGroup>
                    </Form>
                  )}
                  {previewTags.length > 0 && registryPrefix && (
                    <ul style={{ marginTop: 8 }}>
                      {previewTags.map((tag) => (
                        <li key={tag}>
                          <code className="mirror-mono">{registryPrefix}/rhacs/scanner-db:{tag}</code>
                        </li>
                      ))}
                    </ul>
                  )}
                  {spec.acsScannerDB && scannerMode !== 'disabled' && (
                    <p style={{ marginTop: 8 }}>
                      Refresh outcomes are in the publisher pod logs.{' '}
                      <a href={`/k8s/ns/${encodeURIComponent(target.namespace)}/deployments/${encodeURIComponent(target.name)}-acs-scanner-db`}>
                        Open publisher deployment
                      </a>
                    </p>
                  )}
                </DescriptionListDescription>
              </DescriptionListGroup>
            </DescriptionList>

            <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 16 }}>
              <FlexItem>
                <Button
                  variant="primary"
                  onClick={save}
                  isDisabled={!loaded || saving || invalid || !spec.registry.trim()}
                  isLoading={saving}
                >
                  Save
                </Button>
              </FlexItem>
              <FlexItem>
                <Button variant="secondary" onClick={resetCore} isDisabled={!loaded || saving}>
                  Reset
                </Button>
              </FlexItem>
            </Flex>
          </CardBody>
        </Card>
      </FlexItem>

      {loaded && (
        <>
          <FlexItem>
            <TargetNetworkingSection
              namespace={target.namespace}
              targetName={target.name}
              expose={persistedSpec.expose}
              proxy={persistedSpec.proxy}
              caBundle={persistedSpec.caBundle}
              defaults={persistedSpec.defaults}
              onSaved={() => refreshSection('networking')}
            />
          </FlexItem>
          <FlexItem>
            <TargetSchedulingSection
              namespace={target.namespace}
              targetName={target.name}
              workerStorage={persistedSpec.workerStorage}
              maxRetries={persistedSpec.maxRetries}
              manager={persistedSpec.manager}
              worker={persistedSpec.worker}
              defaults={persistedSpec.defaults}
              onSaved={refreshSection}
            />
          </FlexItem>
        </>
      )}

      <FlexItem>
        <TargetCleanupSection
          namespace={target.namespace}
          targetName={target.name}
          onPolicyChanged={onReloadTarget}
        />
      </FlexItem>
    </Flex>
  );
};
