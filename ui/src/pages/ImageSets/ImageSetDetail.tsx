import React, { useEffect, useState } from 'react';
import {
  Alert,
  Breadcrumb,
  BreadcrumbItem,
  Button,
  Card,
  CardBody,
  CardTitle,
  Checkbox,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  Flex,
  FlexItem,
  FormGroup,
  FormHelperText,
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
import { Link, useParams } from '@router';
import { ConfirmationModal } from '@compat';
import {
  getHelmRepositories,
  getBlockedImages,
  getAdditionalImages,
  getOperators,
  getImageSetHealth,
  getImageSetSettings,
  getTarget,
  patchHelmRepositories,
  patchBlockedImages,
  patchAdditionalImages,
  patchOperators,
  patchImageSetSettings,
  triggerRecollect,
  triggerForceResync,
} from '../../api/client';
import type {
  AdditionalImageEntry,
  HelmChart,
  HelmRepository,
  OperatorEntry,
  TargetDetail,
  HealthCondition,
  ImageSetHealth,
  ImageSetSummary,
} from '../../api/types';
import { StatusPill, computeStatus } from '../../components/StatusPill';
import { ProgressBar } from '../../components/ProgressBar';
import { ResourcesView } from '../../components/ResourcesView';
import { OCI_ARCHITECTURES } from '../../constants/architectures';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

type ImageSetDetailParams = {
  targetName?: string;
  imageSetName?: string;
};

const StatBox: React.FC<{ label: string; value: number; color?: string }> = ({ label, value, color }) => (
  <div>
    <div className="mirror-stat-label">{label}</div>
    <div className="mirror-stat-value" style={color ? { color } : undefined}>
      {value.toLocaleString()}
    </div>
  </div>
);

export const ImageSetDetail: React.FC = () => {
  const params = useParams<ImageSetDetailParams>();
  let { targetName, imageSetName } = params;

  if (!targetName) {
    const m = window.location.pathname.match(/\/oc-mirror\/targets\/([^/]+)\/imagesets\/([^/]+)/);
    if (m) { targetName = m[1]; imageSetName = m[2]; }
  }

  const [target, setTarget] = useState<TargetDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [activeTab, setActiveTab] = useState<string | number>('overview');

  const [helmRepos, setHelmRepos] = useState<HelmRepository[]>([]);
  const [helmLoading, setHelmLoading] = useState(true);
  const [helmSaving, setHelmSaving] = useState(false);
  const [helmDirty, setHelmDirty] = useState(false);
  const [helmError, setHelmError] = useState<string | null>(null);

  const [regexPatterns, setRegexPatterns] = useState<string[]>([]);
  const [rulesLoaded, setRulesLoaded] = useState(false);
  const [blockedImages, setBlockedImages] = useState<string[]>([]);
  const [blockedLoading, setBlockedLoading] = useState(true);
  const [blockedSaving, setBlockedSaving] = useState(false);
  const [blockedDirty, setBlockedDirty] = useState(false);
  const [blockedError, setBlockedError] = useState<string | null>(null);
  const [newBlockedName, setNewBlockedName] = useState('');

  const [additionalImages, setAdditionalImages] = useState<AdditionalImageEntry[]>([]);
  const [additionalLoading, setAdditionalLoading] = useState(true);
  const [additionalSaving, setAdditionalSaving] = useState(false);
  const [additionalDirty, setAdditionalDirty] = useState(false);
  const [additionalError, setAdditionalError] = useState<string | null>(null);

  const [operators, setOperators] = useState<OperatorEntry[]>([]);
  const [operatorsLoading, setOperatorsLoading] = useState(true);
  const [operatorsSaving, setOperatorsSaving] = useState(false);
  const [operatorsDirty, setOperatorsDirty] = useState(false);
  const [operatorsError, setOperatorsError] = useState<string | null>(null);

  const [architectures, setArchitectures] = useState<string[]>([]);
  const [savedArchitectures, setSavedArchitectures] = useState<string[]>([]);
  const [skipMissing, setSkipMissing] = useState(false);
  const [savedSkipMissing, setSavedSkipMissing] = useState(false);
  const [archSaving, setArchSaving] = useState(false);
  const [archError, setArchError] = useState<string | null>(null);
  const [settingsLoaded, setSettingsLoaded] = useState(false);
  const [requireSignedImages, setRequireSignedImages] = useState(false);
  const [settingsLoading, setSettingsLoading] = useState(true);
  const [settingsSaving, setSettingsSaving] = useState(false);
  const [settingsError, setSettingsError] = useState<string | null>(null);

  const [health, setHealth] = useState<ImageSetHealth | null>(null);
  const [healthError, setHealthError] = useState('');
  useEffect(() => {
    let active = true;
    setHealth(null);
    setHealthError('');
    if (!target?.namespace || !imageSetName) return;
    const refresh = () => getImageSetHealth(target.namespace, imageSetName).then((value) => {
      if (active) { setHealth(value); setHealthError(''); }
    }).catch((e: Error) => { if (active) { setHealth(null); setHealthError(e.message); } });
    refresh();
    const timer = setInterval(refresh, 30000);
    return () => { active = false; clearInterval(timer); };
  }, [target?.namespace, imageSetName]);
  const [forceResyncOpen, setForceResyncOpen] = useState(false);
  const [forceResyncing, setForceResyncing] = useState(false);
  const [recollecting, setRecollecting] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);
  const [actionSuccess, setActionSuccess] = useState<string | null>(null);

  const load = () => {
    if (!targetName) return;
    setLoading(true);
    getTarget(targetName)
      .then(setTarget)
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  };

  useEffect(() => {
    load();
    const interval = setInterval(load, 30_000);
    return () => clearInterval(interval);
  }, [targetName]);

  const confirmForceResync = async () => {
    if (!target?.namespace || !imageSetName) return;
    setForceResyncing(true);
    setActionError(null);
    setActionSuccess(null);
    try {
      await triggerForceResync(target.namespace, imageSetName);
      setActionSuccess('Force resync requested. All images will be re-verified and transferred, including images already marked as mirrored.');
      setForceResyncOpen(false);
    } catch (e: unknown) {
      setActionError(`Failed to force resync: ${e instanceof Error ? e.message : String(e)}`);
      setForceResyncOpen(false);
    } finally {
      setForceResyncing(false);
    }
  };

  const handleRecollect = async () => {
    if (!target?.namespace || !imageSetName) return;
    setRecollecting(true);
    setActionError(null);
    setActionSuccess(null);
    try {
      await triggerRecollect(target.namespace, imageSetName);
      setActionSuccess('Recollect requested. Upstream content will be re-resolved and failed images retried; already mirrored images will not be force-transferred.');
    } catch (e: unknown) {
      setActionError(`Failed to recollect ImageSet: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      setRecollecting(false);
    }
  };

  useEffect(() => {
    if (!target?.namespace || !imageSetName) return;
    setHelmLoading(true);
    getHelmRepositories(target.namespace, imageSetName)
      .then((spec) => {
        setHelmRepos(spec.repositories ?? []);
        setHelmDirty(false);
      })
      .catch((e: Error) => setHelmError(e.message))
      .finally(() => setHelmLoading(false));
  }, [target?.namespace, imageSetName]);

  const addHelmRepo = () => {
    setHelmRepos((prev) => [...prev, { name: '', url: '', charts: [] }]);
    setHelmDirty(true);
  };

  const removeHelmRepo = (idx: number) => {
    setHelmRepos((prev) => prev.filter((_, i) => i !== idx));
    setHelmDirty(true);
  };

  const updateHelmRepo = (idx: number, field: 'name' | 'url', value: string) => {
    setHelmRepos((prev) => prev.map((r, i) => (i === idx ? { ...r, [field]: value } : r)));
    setHelmDirty(true);
  };

  const addHelmChart = (repoIdx: number) => {
    setHelmRepos((prev) =>
      prev.map((r, i) => (i === repoIdx ? { ...r, charts: [...r.charts, { name: '', version: '' }] } : r)),
    );
    setHelmDirty(true);
  };

  const removeHelmChart = (repoIdx: number, chartIdx: number) => {
    setHelmRepos((prev) =>
      prev.map((r, i) => (i === repoIdx ? { ...r, charts: r.charts.filter((_, ci) => ci !== chartIdx) } : r)),
    );
    setHelmDirty(true);
  };

  const updateHelmChart = (repoIdx: number, chartIdx: number, changes: Partial<HelmChart>) => {
    setHelmRepos((prev) =>
      prev.map((r, i) =>
        i === repoIdx
          ? { ...r, charts: r.charts.map((c, ci) => (ci === chartIdx ? { ...c, ...changes } : c)) }
          : r,
      ),
    );
    setHelmDirty(true);
  };

  const saveHelmRepos = async () => {
    if (!target?.namespace || !imageSetName) return;
    setHelmSaving(true);
    setHelmError(null);
    try {
      const repositories = helmRepos.map((repo) => ({
        ...repo,
        charts: repo.charts.map((chart) => {
          if (!chart.imagePaths) return chart;
          return { ...chart, imagePaths: chart.imagePaths.map((path) => path.trim()).filter(Boolean) };
        }),
      }));
      await patchHelmRepositories(target.namespace, imageSetName, repositories);
      setHelmRepos(repositories);
      setHelmDirty(false);
    } catch (e: unknown) {
      setHelmError(e instanceof Error ? e.message : String(e));
    } finally {
      setHelmSaving(false);
    }
  };

  useEffect(() => {
    if (!target?.namespace || !imageSetName) return;
    setBlockedLoading(true);
    setRulesLoaded(false);
    getBlockedImages(target.namespace, imageSetName)
      .then((spec) => {
        setBlockedImages(spec.blockedImages ?? []);
        setRegexPatterns(spec.regexPatterns ?? []);
        setRulesLoaded(true);
        setBlockedDirty(false);
      })
      .catch((e: Error) => setBlockedError(e.message))
      .finally(() => setBlockedLoading(false));
  }, [target?.namespace, imageSetName]);

  const addBlockedImage = () => {
    const name = newBlockedName.trim();
    if (!name || blockedImages.includes(name)) return;
    setBlockedImages((prev) => [...prev, name]);
    setNewBlockedName('');
    setBlockedDirty(true);
  };

  const removeBlockedImage = (name: string) => {
    setBlockedImages((prev) => prev.filter((n) => n !== name));
    setBlockedDirty(true);
  };

  const saveBlockedImages = async () => {
    if (!target?.namespace || !imageSetName) return;
    setBlockedSaving(true);
    setBlockedError(null);
    try {
      await patchBlockedImages(target.namespace, imageSetName, blockedImages, regexPatterns.map((line) => line.trim()).filter(Boolean));
      setBlockedDirty(false);
    } catch (e: unknown) {
      setBlockedError(e instanceof Error ? e.message : String(e));
    } finally {
      setBlockedSaving(false);
    }
  };

  useEffect(() => {
    if (!target?.namespace || !imageSetName) return;
    setAdditionalLoading(true);
    getAdditionalImages(target.namespace, imageSetName)
      .then((spec) => {
        setAdditionalImages(spec.additionalImages ?? []);
        setAdditionalDirty(false);
      })
      .catch((e: Error) => setAdditionalError(e.message))
      .finally(() => setAdditionalLoading(false));
  }, [target?.namespace, imageSetName]);

  const addAdditionalImage = () => {
    setAdditionalImages((prev) => [...prev, { name: '', targetRepo: '', targetTag: '' }]);
    setAdditionalDirty(true);
  };

  const removeAdditionalImage = (idx: number) => {
    setAdditionalImages((prev) => prev.filter((_, i) => i !== idx));
    setAdditionalDirty(true);
  };

  const updateAdditionalImage = (idx: number, field: keyof AdditionalImageEntry, value: string) => {
    setAdditionalImages((prev) => prev.map((img, i) => (i === idx ? { ...img, [field]: value } : img)));
    setAdditionalDirty(true);
  };

  const saveAdditionalImages = async () => {
    if (!target?.namespace || !imageSetName) return;
    setAdditionalSaving(true);
    setAdditionalError(null);
    try {
      const cleaned = additionalImages.filter((img) => img.name.trim() !== '');
      await patchAdditionalImages(target.namespace, imageSetName, cleaned);
      setAdditionalImages(cleaned);
      setAdditionalDirty(false);
    } catch (e: unknown) {
      setAdditionalError(e instanceof Error ? e.message : String(e));
    } finally {
      setAdditionalSaving(false);
    }
  };

  useEffect(() => {
    if (!target?.namespace || !imageSetName) return;
    setOperatorsLoading(true);
    getOperators(target.namespace, imageSetName)
      .then((spec) => {
        setOperators(spec.operators ?? []);
        setOperatorsDirty(false);
      })
      .catch((e: Error) => setOperatorsError(e.message))
      .finally(() => setOperatorsLoading(false));
  }, [target?.namespace, imageSetName]);

  const addOperator = () => {
    setOperators((prev) => [...prev, { catalog: '' }]);
    setOperatorsDirty(true);
  };

  const removeOperator = (idx: number) => {
    setOperators((prev) => prev.filter((_, i) => i !== idx));
    setOperatorsDirty(true);
  };

  const updateOperator = (idx: number, field: 'catalog' | 'targetCatalog' | 'targetTag', value: string) => {
    setOperators((prev) => prev.map((op, i) => (i === idx ? { ...op, [field]: value } : op)));
    setOperatorsDirty(true);
  };

  const toggleOperatorFlag = (idx: number, field: 'full' | 'skipDependencies', value: boolean) => {
    setOperators((prev) => prev.map((op, i) => (i === idx ? { ...op, [field]: value } : op)));
    setOperatorsDirty(true);
  };

  const toggleOperatorSignatureVerification = (idx: number, enabled: boolean) => {
    setOperators((prev) =>
      prev.map((op, i) =>
        i === idx
          ? {
              ...op,
              signatureVerification: enabled
                ? { publicKeySecretRef: { name: '', key: '' } }
                : null,
            }
          : op,
      ),
    );
    setOperatorsDirty(true);
    setOperatorsError(null);
  };

  const updateOperatorSignatureRef = (idx: number, field: 'name' | 'key', value: string) => {
    setOperators((prev) =>
      prev.map((op, i) =>
        i === idx
          ? {
              ...op,
              signatureVerification: {
                publicKeySecretRef: {
                  name: op.signatureVerification?.publicKeySecretRef.name ?? '',
                  key: op.signatureVerification?.publicKeySecretRef.key ?? '',
                  [field]: value,
                },
              },
            }
          : op,
      ),
    );
    setOperatorsDirty(true);
    setOperatorsError(null);
  };

  const operatorHasInvalidSignatureRef = (op: OperatorEntry): boolean => {
    if (!op.catalog.trim() || !op.signatureVerification) return false;
    return (
      !op.signatureVerification.publicKeySecretRef.name.trim() ||
      !op.signatureVerification.publicKeySecretRef.key.trim()
    );
  };

  const operatorsHaveValidationErrors = operators.some(operatorHasInvalidSignatureRef);

  const saveOperators = async () => {
    if (!target?.namespace || !imageSetName) return;
    if (operatorsHaveValidationErrors) {
      setOperatorsError('Catalog signature verification requires both a Secret name and key (or turn verification off).');
      return;
    }
    setOperatorsSaving(true);
    setOperatorsError(null);
    try {
      const cleaned: OperatorEntry[] = operators
        .filter((op) => op.catalog.trim() !== '')
        .map((op) => ({
          catalog: op.catalog.trim(),
          targetCatalog: op.targetCatalog?.trim() || undefined,
          targetTag: op.targetTag?.trim() || undefined,
          full: op.full,
          skipDependencies: op.skipDependencies,
          signatureVerification: op.signatureVerification
            ? {
                publicKeySecretRef: {
                  name: op.signatureVerification.publicKeySecretRef.name.trim(),
                  key: op.signatureVerification.publicKeySecretRef.key.trim(),
                },
              }
            : null,
        }));
      await patchOperators(target.namespace, imageSetName, cleaned);
      const spec = await getOperators(target.namespace, imageSetName);
      setOperators(spec.operators ?? []);
      setOperatorsDirty(false);
    } catch (e: unknown) {
      setOperatorsError(e instanceof Error ? e.message : String(e));
    } finally {
      setOperatorsSaving(false);
    }
  };

  useEffect(() => {
    if (!target?.namespace || !imageSetName) return;
    let active = true;
    setSettingsLoaded(false);
    setSettingsLoading(true);
    setArchError(null);
    setSettingsError(null);
    getImageSetSettings(target.namespace, imageSetName)
      .then((s) => {
        if (!active) return;
        const loadedArchs = s.architectures ?? [];
        const loadedSkip = s.skipMissingArchitectures ?? false;
        setRequireSignedImages(s.requireSignedImages);
        setArchitectures(loadedArchs);
        setSavedArchitectures(loadedArchs);
        setSkipMissing(loadedSkip);
        setSavedSkipMissing(loadedSkip);
        setSettingsLoaded(true);
      })
      .catch((e: Error) => { if (active) setSettingsError(e.message); })
      .finally(() => { if (active) setSettingsLoading(false); });
    return () => { active = false; };
  }, [target?.namespace, imageSetName]);

  const archDirty =
    skipMissing !== savedSkipMissing ||
    architectures.length !== savedArchitectures.length ||
    architectures.some((a) => !savedArchitectures.includes(a));

  const ociArchitectureOptions = [
    ...OCI_ARCHITECTURES,
    ...architectures.filter((a) => !(OCI_ARCHITECTURES as readonly string[]).includes(a)),
  ];

  const toggleArchitecture = (arch: string, checked: boolean) => {
    setArchitectures((prev) =>
      checked
        ? (prev.includes(arch) ? prev : [...prev, arch])
        : prev.filter((a) => a !== arch),
    );
    setArchError(null);
  };

  const resetArchitectures = () => {
    setArchitectures(savedArchitectures);
    setSkipMissing(savedSkipMissing);
    setArchError(null);
  };

  const saveArchitectures = async () => {
    if (!target?.namespace || !imageSetName || !settingsLoaded) return;
    setArchSaving(true);
    setArchError(null);
    try {
      await patchImageSetSettings(target.namespace, imageSetName, {
        architectures,
        skipMissingArchitectures: skipMissing,
      });
      setSavedArchitectures(architectures);
      setSavedSkipMissing(skipMissing);
    } catch (e: unknown) {
      setArchError(e instanceof Error ? e.message : String(e));
    } finally {
      setArchSaving(false);
    }
  };

  const toggleRequireSignedImages = async (checked: boolean) => {
    if (!target?.namespace || !imageSetName) return;
    const previous = requireSignedImages;
    setRequireSignedImages(checked);
    setSettingsSaving(true);
    setSettingsError(null);
    try {
      await patchImageSetSettings(target.namespace, imageSetName, { requireSignedImages: checked });
    } catch (e: unknown) {
      setRequireSignedImages(previous);
      setSettingsError(e instanceof Error ? e.message : String(e));
    } finally {
      setSettingsSaving(false);
    }
  };

  if (loading && !target) return <PageSection><Spinner /></PageSection>;
  if (error) return (
    <PageSection>
      <Alert variant="danger" title="Failed to load ImageSet" isInline>{error}</Alert>
    </PageSection>
  );

  const is: ImageSetSummary | undefined = target?.imageSets.find((s) => s.name === imageSetName);

  if (target && !is) {
    return (
      <PageSection>
        <Alert variant="warning" title={`ImageSet "${imageSetName}" not found in target "${targetName}"`} isInline />
      </PageSection>
    );
  }

  if (!is || !target) return null;

  const status = computeStatus(is.total, is.mirrored, is.pending, is.failed);
  const targetHealth = health?.targets.find((row) => row.name === target.name);
  const noBoundTargets = health !== null && health.targets.length === 0;
  const conditionColor = (c: HealthCondition): 'green' | 'red' | 'grey' => {
    if (c.status === 'True') return 'green';
    if (c.status === 'False') return 'red';
    return 'grey';
  };
  const renderConditions = (rows?: HealthCondition[] | null) => {
    if (!rows || rows.length === 0) return 'None';
    return (
      <Flex direction={{ default: 'column' }} gap={{ default: 'gapSm' }}>
        {rows.map((c) => {
          const stale = health !== null && c.observedGeneration !== health.generation;
          return (
            <FlexItem key={c.type}>
              <Flex gap={{ default: 'gapXs' }} alignItems={{ default: 'alignItemsCenter' }} flexWrap={{ default: 'wrap' }}>
                <FlexItem>
                  <Label isCompact color={conditionColor(c)}>
                    {c.type}: {c.status}
                  </Label>
                </FlexItem>
                {c.reason && (
                  <FlexItem>
                    <Label isCompact color="grey">{c.reason}</Label>
                  </FlexItem>
                )}
                <FlexItem>
                  <Label isCompact color={stale ? 'orange' : 'grey'}>
                    generation {c.observedGeneration}{stale ? ' (stale)' : ''}
                  </Label>
                </FlexItem>
              </Flex>
              {c.message && <div className="mirror-sub-text">{c.message}</div>}
            </FlexItem>
          );
        })}
      </Flex>
    );
  };
  const targetResources = target.resources.filter((r) => r.type === 'yaml' && !r.catalogSlug);
  const configuredCatalogs = is.configuredCatalogs ?? is.catalogs;
  const targetCatalogs = target.catalogs;
  const imageSetCatalogs = targetCatalogs.filter((c) => is.catalogs.includes(c.slug));

  return (
    <>
      <PageSection>
        <Breadcrumb style={{ marginBottom: 'var(--pf-v6-global--spacer--md)' }}>
          <BreadcrumbItem><Link to="/oc-mirror/imagesets">ImageSets</Link></BreadcrumbItem>
          <BreadcrumbItem><Link to={`/oc-mirror/targets/${targetName}`}>{targetName}</Link></BreadcrumbItem>
          <BreadcrumbItem isActive>{imageSetName}</BreadcrumbItem>
        </Breadcrumb>

        {healthError && (
          <Alert variant="warning" isInline title="Unable to load target health" style={{ marginBottom: 12 }}>
            {healthError}
          </Alert>
        )}
        {health && (
          <p className="mirror-sub-text" style={{ marginBottom: 8 }}>
            Recollect and Force Resync affect these targets: {health.targets.map((row) => row.name).join(', ') || 'none'}.
          </p>
        )}
        <Flex alignItems={{ default: 'alignItemsCenter' }} style={{ rowGap: 'var(--pf-v6-global--spacer--sm)' }}>
          <FlexItem>
            <Title headingLevel="h1">{imageSetName}</Title>
          </FlexItem>
          <FlexItem align={{ default: 'alignRight' }}>
            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
              <FlexItem><StatusPill status={status} /></FlexItem>
              <FlexItem>
                <Link to={`/oc-mirror/targets/${targetName}/namespaces/${target.namespace}/imagesets/${imageSetName}/releases`}>
                  <Button variant="secondary" size="sm">Browse releases</Button>
                </Link>
              </FlexItem>
              <FlexItem>
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={handleRecollect}
                  isDisabled={recollecting || noBoundTargets}
                  isLoading={recollecting}
                >
                  Recollect
                </Button>
              </FlexItem>
              <FlexItem>
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => {
                    setActionError(null);
                    setActionSuccess(null);
                    setForceResyncOpen(true);
                  }}
                  isDisabled={noBoundTargets}
                >
                  Force Resync
                </Button>
              </FlexItem>
              <FlexItem>
                <Button variant="secondary" size="sm" onClick={load} isDisabled={loading}>
                  Refresh
                </Button>
              </FlexItem>
            </Flex>
          </FlexItem>
        </Flex>
        {actionError && (
          <Alert variant="danger" title="Action failed" isInline style={{ marginTop: 12 }}>
            {actionError}
          </Alert>
        )}
        {actionSuccess && (
          <Alert variant="success" title="Action requested" isInline style={{ marginTop: 12 }}>
            {actionSuccess}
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
          <Tab eventKey="resources" title={<TabTitleText>Resources</TabTitleText>} />
          {imageSetCatalogs.length > 0 && (
            <Tab eventKey="catalogs" title={<TabTitleText>Catalogs</TabTitleText>} />
          )}
          <Tab eventKey="operators" title={<TabTitleText>Operators{operators.length > 0 ? ` (${operators.length})` : ''}</TabTitleText>} />
          <Tab eventKey="helm" title={<TabTitleText>Helm{helmRepos.length > 0 ? ` (${helmRepos.length})` : ''}</TabTitleText>} />
          <Tab eventKey="additional" title={<TabTitleText>Additional Images{additionalImages.length > 0 ? ` (${additionalImages.length})` : ''}</TabTitleText>} />
          <Tab eventKey="blocked" title={<TabTitleText>Blocked Images{blockedImages.length + regexPatterns.filter(Boolean).length > 0 ? ` (${blockedImages.length + regexPatterns.filter(Boolean).length})` : ''}</TabTitleText>} />
        </Tabs>
      </PageSection>

      <PageSection>
        {activeTab === 'overview' && (
          <div className="mirror-overview-grid">
            <Card>
              <CardTitle>Mirroring progress</CardTitle>
              <CardBody>
                <ProgressBar total={is.total} mirrored={is.mirrored} pending={is.pending} failed={is.failed} />
                <div className="mirror-stat-grid">
                  <StatBox label="Total"    value={is.total} />
                  <StatBox label="Mirrored" value={is.mirrored} color="var(--pf-v6-global--success-color--100)" />
                  <StatBox label="Pending"  value={is.pending}  color="var(--pf-v6-global--warning-color--100)" />
                  <StatBox label="Failed"   value={is.failed}   color="var(--pf-v6-global--danger-color--100)"  />
                </div>
              </CardBody>
            </Card>

            <Card>
              <CardTitle>Details</CardTitle>
              <CardBody>
                <DescriptionList isCompact>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Name</DescriptionListTerm>
                    <DescriptionListDescription>{is.name}</DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Mirror Target</DescriptionListTerm>
                    <DescriptionListDescription>
                      <Link to={`/oc-mirror/targets/${targetName}`}>
                        <Label isCompact color="grey">{targetName}</Label>
                      </Link>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Namespace</DescriptionListTerm>
                    <DescriptionListDescription>{target.namespace}</DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Health for {target.name}</DescriptionListTerm>
                    <DescriptionListDescription>
                      {targetHealth ? (
                        <>
                          <div className="mirror-sub-text" style={{ marginBottom: 8 }}>
                            Resolved generation {targetHealth.observedGeneration} of {health?.generation}. Last upstream success:{' '}
                            {targetHealth.lastSuccessfulPollTime ? new Date(targetHealth.lastSuccessfulPollTime).toLocaleString() : 'Awaiting first resolution'}.
                          </div>
                          {renderConditions(targetHealth.conditions)}
                          {(targetHealth.recollectPending || targetHealth.forceResyncPending) && (
                            <Flex gap={{ default: 'gapXs' }} style={{ marginTop: 8 }}>
                              {targetHealth.recollectPending && (
                                <FlexItem><Label isCompact color="blue">Recollect pending</Label></FlexItem>
                              )}
                              {targetHealth.forceResyncPending && (
                                <FlexItem><Label isCompact color="blue">Force Resync pending</Label></FlexItem>
                              )}
                            </Flex>
                          )}
                          <div style={{ marginTop: 8 }}>
                            <Link to={`/oc-mirror/targets/${encodeURIComponent(target.name)}/failures?imageSet=${encodeURIComponent(is.name)}`}>
                              Pending and failed images
                            </Link>
                          </div>
                        </>
                      ) : (healthError ? 'Unavailable' : 'Awaiting target health')}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>All bound targets</DescriptionListTerm>
                    <DescriptionListDescription>
                      {health ? renderConditions(health.conditions) : (healthError ? 'Unavailable' : 'Awaiting target health')}
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Found</DescriptionListTerm>
                    <DescriptionListDescription>
                      <Label isCompact color={is.found ? 'green' : 'red'}>
                        {is.found ? 'Yes' : 'No'}
                      </Label>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Resources</DescriptionListTerm>
                    <DescriptionListDescription>{targetResources.length} target-wide, {is.resources.length} catalog manifests</DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>OCI image architectures</DescriptionListTerm>
                    <DescriptionListDescription>
                      {settingsLoading ? (
                        <Spinner size="sm" />
                      ) : (
                        <>
                          <FormGroup
                            role="group"
                            fieldId="oci-image-architectures"
                            hasNoPaddingTop
                            label={architectures.length ? 'Selected manifest-list children' : 'All architectures (default)'}
                          >
                            <Flex gap={{ default: 'gapMd' }} flexWrap={{ default: 'wrap' }}>
                              {ociArchitectureOptions.map((arch) => (
                                <FlexItem key={arch}>
                                  <Checkbox
                                    id={`oci-arch-${arch}`}
                                    label={arch}
                                    isChecked={architectures.includes(arch)}
                                    isDisabled={archSaving || !settingsLoaded}
                                    onChange={(_e, checked) => toggleArchitecture(arch, checked)}
                                  />
                                </FlexItem>
                              ))}
                            </Flex>
                          </FormGroup>
                          <div style={{ marginTop: 8 }}>
                            <Checkbox
                              id="oci-skip-missing-architectures"
                              label="Skip missing upstream architectures"
                              isChecked={skipMissing}
                              isDisabled={archSaving || !settingsLoaded}
                              onChange={(_e, checked) => {
                                setSkipMissing(checked);
                                setArchError(null);
                              }}
                            />
                          </div>
                          <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 8 }}>
                            <FlexItem>
                              <Button
                                variant="primary"
                                size="sm"
                                onClick={saveArchitectures}
                                isDisabled={!archDirty || archSaving || !settingsLoaded}
                                isLoading={archSaving}
                              >
                                Save
                              </Button>
                            </FlexItem>
                            {archDirty && (
                              <FlexItem>
                                <Button
                                  variant="link"
                                  size="sm"
                                  onClick={resetArchitectures}
                                  isDisabled={archSaving}
                                >
                                  Reset
                                </Button>
                              </FlexItem>
                            )}
                          </Flex>
                          {archError && (
                            <Alert variant="danger" title="Failed to save" isInline isPlain style={{ marginTop: 8 }}>
                              {archError}
                            </Alert>
                          )}
                        </>
                      )}
                      <p style={{ marginTop: 8 }}>
                        An empty selection copies all architectures. The manifest digest stays unchanged.
                        Pulls for omitted architectures can fail. The Delete cleanup policy removes deselected children.
                        These settings apply to live copies only. Select release payload architectures in the release editor.
                      </p>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                  <DescriptionListGroup>
                    <DescriptionListTerm>Require signed images</DescriptionListTerm>
                    <DescriptionListDescription>
                      {settingsLoading ? (
                        <Spinner size="sm" />
                      ) : (
                        <Switch
                          aria-label="Require signed images"
                          isChecked={requireSignedImages}
                          isDisabled={settingsSaving || !settingsLoaded}
                          onChange={(_e, checked) => toggleRequireSignedImages(checked)}
                        />
                      )}
                      {settingsError && (
                        <Alert variant="danger" title="Failed to save" isInline isPlain style={{ marginTop: 8 }}>
                          {settingsError}
                        </Alert>
                      )}
                      <p style={{ marginTop: 8 }}>
                        ImageSet-wide presence check: requires every mirrored image to carry a well-formed cosign
                        signature at the destination, without pinning a specific signer key. To cryptographically verify
                        an operator catalog index against a trusted public key before mirroring, configure{' '}
                        <strong>Verify catalog signature</strong> on that catalog in the <strong>Operators</strong> tab.
                      </p>
                    </DescriptionListDescription>
                  </DescriptionListGroup>
                </DescriptionList>
              </CardBody>
            </Card>
          </div>
        )}

        {activeTab === 'resources' && (
          <Card><CardBody>
            {target.resourceLookupIncomplete && <Alert variant="warning" isInline title="Resource inventory is incomplete. Check your access to ImageSets and ConfigMaps." />}
            <Title headingLevel="h3">Target-wide resources for {target.name}</Title>
            {targetResources.length ? <ResourcesView resources={targetResources} /> :
              !target.resourceLookupIncomplete && <p>Waiting for target-wide resources.</p>}
            <Title headingLevel="h3">Catalog resources for {is.name}</Title>
            {is.resources.length > 0 && <ResourcesView resources={is.resources} />}
            {!target.resourceLookupIncomplete && (configuredCatalogs.length === 0 ? <p>No operator catalogs configured.</p> :
              configuredCatalogs.filter((slug) => !is.resources.some((link) => link.catalogSlug === slug))
                .map((slug) => <p key={slug}>Waiting for catalog manifests for {slug}.</p>))}
          </CardBody></Card>
        )}

        {activeTab === 'catalogs' && (
          <Card>
            <CardTitle>Operator catalogs</CardTitle>
            <CardBody style={{ padding: 0 }}>
              <Table aria-label="Catalogs" variant="compact">
                <Thead>
                  <Tr><Th>Slug</Th><Th>Source</Th><Th>Browse</Th></Tr>
                </Thead>
                <Tbody>
                  {imageSetCatalogs.map((c) => (
                    <Tr key={c.slug}>
                      <Td dataLabel="Slug"><strong>{c.slug}</strong></Td>
                      <Td dataLabel="Source"><code className="mirror-mono">{c.source}</code></Td>
                      <Td dataLabel="Browse">
                        <Link to={`/oc-mirror/targets/${targetName}/namespaces/${target.namespace}/imagesets/${imageSetName}/catalogs/${c.slug}`}>
                          <Button variant="link" size="sm" isInline>Browse packages</Button>
                        </Link>
                      </Td>
                    </Tr>
                  ))}
                </Tbody>
              </Table>
            </CardBody>
          </Card>
        )}

        {activeTab === 'operators' && (
          <Card>
            <CardTitle>Operator catalogs (spec)</CardTitle>
            <CardBody>
              <p style={{ marginBottom: 16 }}>
                Catalogs to mirror. Package filters (channels, version bounds,{' '}
                <code className="mirror-mono">previousVersions</code>,{' '}
                <code className="mirror-mono">defaultChannel</code>, and pinned bundles) for an already-resolved
                catalog are edited from the <strong>Catalogs</strong> tab once it appears there; adding a catalog here
                starts with no filters (mirrors everything) until configured. Per-catalog{' '}
                <strong>Signature verification</strong> verifies the catalog index image against a pinned cosign public
                key Secret in namespace <code className="mirror-mono">{target.namespace}</code> before resolution —
                unlike ImageSet-wide <strong>Require signed images</strong> (Overview tab), which only checks signature
                presence across all mirrored images without pinning a key. Only the Secret name and key reference are
                stored; Secret contents are never retrieved or displayed.
              </p>
              {operatorsError && (
                <Alert variant="danger" title="Failed to load or save operators" isInline style={{ marginBottom: 16 }}>
                  {operatorsError}
                </Alert>
              )}
              {operatorsLoading ? (
                <Spinner size="md" />
              ) : (
                <>
                  {operators.map((op, idx) => {
                    const sigRef = op.signatureVerification?.publicKeySecretRef;
                    const sigEnabled = op.signatureVerification != null;
                    const nameMissing = sigEnabled && !sigRef?.name.trim();
                    const keyMissing = sigEnabled && !sigRef?.key.trim();
                    return (
                      <Card key={idx} isCompact style={{ marginBottom: 16 }}>
                        <CardBody>
                          <Flex gap={{ default: 'gapMd' }} alignItems={{ default: 'alignItemsFlexEnd' }} flexWrap={{ default: 'wrap' }}>
                            <FlexItem grow={{ default: 'grow' }} style={{ minWidth: 260 }}>
                              <FormGroup label="Catalog" isRequired fieldId={`operator-catalog-${idx}`}>
                                <TextInput
                                  id={`operator-catalog-${idx}`}
                                  aria-label="Catalog"
                                  placeholder="e.g. registry.redhat.io/redhat/redhat-operator-index:v4.21"
                                  value={op.catalog}
                                  onChange={(_e, v) => updateOperator(idx, 'catalog', v)}
                                />
                              </FormGroup>
                            </FlexItem>
                            <FlexItem style={{ minWidth: 180 }}>
                              <FormGroup label="Target catalog" fieldId={`operator-target-catalog-${idx}`}>
                                <TextInput
                                  id={`operator-target-catalog-${idx}`}
                                  aria-label="Target catalog"
                                  placeholder="(default)"
                                  value={op.targetCatalog ?? ''}
                                  onChange={(_e, v) => updateOperator(idx, 'targetCatalog', v)}
                                />
                              </FormGroup>
                            </FlexItem>
                            <FlexItem style={{ minWidth: 140 }}>
                              <FormGroup label="Target tag" fieldId={`operator-target-tag-${idx}`}>
                                <TextInput
                                  id={`operator-target-tag-${idx}`}
                                  aria-label="Target tag"
                                  placeholder="(default)"
                                  value={op.targetTag ?? ''}
                                  onChange={(_e, v) => updateOperator(idx, 'targetTag', v)}
                                />
                              </FormGroup>
                            </FlexItem>
                            <FlexItem>
                              <Button
                                variant="plain"
                                size="sm"
                                onClick={() => removeOperator(idx)}
                                aria-label={`Remove catalog ${op.catalog}`}
                              >
                                ×
                              </Button>
                            </FlexItem>
                          </Flex>

                          <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 10 }} alignItems={{ default: 'alignItemsCenter' }} flexWrap={{ default: 'wrap' }}>
                            {op.packagesConfigured && (
                              <FlexItem><Label isCompact color="blue">packages configured</Label></FlexItem>
                            )}
                            {op.catalogSourceConfigured && (
                              <FlexItem><Label isCompact>CatalogSource options configured</Label></FlexItem>
                            )}
                            {sigEnabled && sigRef?.name.trim() && sigRef?.key.trim() && (
                              <FlexItem>
                                <Label isCompact color="purple">
                                  signature-verified: {sigRef.name.trim()}/{sigRef.key.trim()}
                                </Label>
                              </FlexItem>
                            )}
                          </Flex>

                          <Flex gap={{ default: 'gapLg' }} style={{ marginTop: 12 }} alignItems={{ default: 'alignItemsCenter' }} flexWrap={{ default: 'wrap' }}>
                            <FlexItem>
                              <Switch
                                id={`operator-full-${idx}`}
                                label="Mirror full catalog"
                                isChecked={!!op.full}
                                onChange={(_e, checked) => toggleOperatorFlag(idx, 'full', checked)}
                              />
                            </FlexItem>
                            <FlexItem>
                              <Switch
                                id={`operator-skip-deps-${idx}`}
                                label="Skip dependencies"
                                isChecked={!!op.skipDependencies}
                                onChange={(_e, checked) => toggleOperatorFlag(idx, 'skipDependencies', checked)}
                              />
                            </FlexItem>
                            <FlexItem>
                              <Checkbox
                                id={`operator-sig-verify-${idx}`}
                                label="Verify catalog signature (cosign public key Secret)"
                                isChecked={sigEnabled}
                                onChange={(_e, checked) => toggleOperatorSignatureVerification(idx, checked)}
                              />
                            </FlexItem>
                          </Flex>

                          {sigEnabled && (
                            <div style={{ marginTop: 12, paddingTop: 12, borderTop: '1px solid var(--pf-v6-global--BorderColor--100)' }}>
                              <Flex gap={{ default: 'gapMd' }} alignItems={{ default: 'alignItemsFlexStart' }} flexWrap={{ default: 'wrap' }}>
                                <FlexItem style={{ minWidth: 220, flex: '1 1 220px' }}>
                                  <FormGroup label="Public key Secret name" isRequired fieldId={`operator-sig-secret-${idx}`}>
                                    <TextInput
                                      id={`operator-sig-secret-${idx}`}
                                      aria-label={`Public key Secret name for ${op.catalog || 'catalog'}`}
                                      placeholder="e.g. acme-catalog-key"
                                      value={sigRef?.name ?? ''}
                                      validated={nameMissing ? 'error' : 'default'}
                                      onChange={(_e, v) => updateOperatorSignatureRef(idx, 'name', v)}
                                    />
                                    <FormHelperText>
                                      <HelperText>
                                        <HelperTextItem variant={nameMissing ? 'error' : 'default'}>
                                          {nameMissing
                                            ? 'Secret name is required when signature verification is enabled.'
                                            : `Secret in namespace ${target.namespace}. Reference only; contents are never fetched.`}
                                        </HelperTextItem>
                                      </HelperText>
                                    </FormHelperText>
                                  </FormGroup>
                                </FlexItem>
                                <FlexItem style={{ minWidth: 180, flex: '1 1 180px' }}>
                                  <FormGroup label="Secret key" isRequired fieldId={`operator-sig-key-${idx}`}>
                                    <TextInput
                                      id={`operator-sig-key-${idx}`}
                                      aria-label={`Secret key for ${op.catalog || 'catalog'}`}
                                      placeholder="e.g. cosign.pub"
                                      value={sigRef?.key ?? ''}
                                      validated={keyMissing ? 'error' : 'default'}
                                      onChange={(_e, v) => updateOperatorSignatureRef(idx, 'key', v)}
                                    />
                                    <FormHelperText>
                                      <HelperText>
                                        <HelperTextItem variant={keyMissing ? 'error' : 'default'}>
                                          {keyMissing
                                            ? 'Secret key is required when signature verification is enabled.'
                                            : 'Data key holding the PEM-encoded cosign public key.'}
                                        </HelperTextItem>
                                      </HelperText>
                                    </FormHelperText>
                                  </FormGroup>
                                </FlexItem>
                                <FlexItem style={{ paddingTop: 28 }}>
                                  <Button
                                    variant="link"
                                    size="sm"
                                    isInline
                                    onClick={() => toggleOperatorSignatureVerification(idx, false)}
                                  >
                                    Clear verification
                                  </Button>
                                </FlexItem>
                              </Flex>
                            </div>
                          )}
                        </CardBody>
                      </Card>
                    );
                  })}
                  {operators.length === 0 && (
                    <p>No operator catalogs configured.</p>
                  )}

                  <Flex style={{ marginTop: 16 }}>
                    <FlexItem>
                      <Button variant="secondary" onClick={addOperator}>
                        + Add catalog
                      </Button>
                    </FlexItem>
                    <FlexItem>
                      <Button
                        variant="primary"
                        onClick={saveOperators}
                        isDisabled={!operatorsDirty || operatorsSaving || operatorsHaveValidationErrors}
                        isLoading={operatorsSaving}
                      >
                        Save
                      </Button>
                    </FlexItem>
                  </Flex>
                </>
              )}
            </CardBody>
          </Card>
        )}

        {activeTab === 'helm' && (
          <Card>
            <CardTitle>Helm chart repositories</CardTitle>
            <CardBody>
              <p>
                Charts are downloaded, rendered, and scanned for container image
                references (default paths plus any custom <code className="mirror-mono">imagePaths</code>).
                Enter one Kubernetes JSONPath per line, for example <code>{'{.spec.workers[*].image}'}</code>.
                Clear the list to use only the default container and init-container paths.
                Local charts are currently unsupported. Leave chart version empty to resolve the latest.
              </p>
              {helmError && (
                <Alert variant="danger" title="Failed to load or save Helm repositories" isInline style={{ marginBottom: 16 }}>
                  {helmError}
                </Alert>
              )}
              {helmLoading ? (
                <Spinner size="md" />
              ) : (
                <>
                  {helmRepos.map((repo, repoIdx) => (
                    <Card key={repoIdx} isCompact style={{ marginBottom: 16 }}>
                      <CardBody>
                        <Flex style={{ marginBottom: 8 }} alignItems={{ default: 'alignItemsFlexEnd' }}>
                          <FlexItem>
                            <TextInput
                              aria-label="Repository name"
                              placeholder="Repository name"
                              value={repo.name}
                              onChange={(_e, v) => updateHelmRepo(repoIdx, 'name', v)}
                              style={{ width: 160 }}
                            />
                          </FlexItem>
                          <FlexItem grow={{ default: 'grow' }}>
                            <TextInput
                              aria-label="Repository URL"
                              placeholder="https://charts.example.com"
                              value={repo.url}
                              onChange={(_e, v) => updateHelmRepo(repoIdx, 'url', v)}
                            />
                          </FlexItem>
                          <FlexItem>
                            <Button variant="plain" onClick={() => removeHelmRepo(repoIdx)} aria-label={`Remove repository ${repo.name}`}>
                              ×
                            </Button>
                          </FlexItem>
                        </Flex>

                        <Table aria-label={`Charts for ${repo.name}`} variant="compact">
                          <Thead>
                            <Tr><Th>Chart name</Th><Th>Version</Th><Th>Additional image paths</Th><Th screenReaderText="Actions" /></Tr>
                          </Thead>
                          <Tbody>
                            {repo.charts.map((chart, chartIdx) => (
                              <Tr key={chartIdx}>
                                <Td dataLabel="Chart name">
                                  <TextInput
                                    aria-label="Chart name"
                                    value={chart.name}
                                    onChange={(_e, v) => updateHelmChart(repoIdx, chartIdx, { name: v })}
                                  />
                                </Td>
                                <Td dataLabel="Version">
                                  <TextInput
                                    aria-label="Chart version"
                                    placeholder="latest"
                                    value={chart.version ?? ''}
                                    onChange={(_e, v) => updateHelmChart(repoIdx, chartIdx, { version: v })}
                                  />
                                </Td>
                                <Td dataLabel="Additional image paths">
                                  <TextArea
                                    aria-label={`Additional image paths for ${chart.name || 'chart'}`}
                                    placeholder="{.spec.workers[*].image}"
                                    rows={2}
                                    resizeOrientation="vertical"
                                    value={(chart.imagePaths ?? []).join('\n')}
                                    onChange={(_e, value) => updateHelmChart(repoIdx, chartIdx, {
                                      imagePaths: value ? value.split('\n') : undefined,
                                    })}
                                  />
                                </Td>
                                <Td dataLabel="Actions">
                                  <Button variant="plain" size="sm" onClick={() => removeHelmChart(repoIdx, chartIdx)} aria-label={`Remove chart ${chart.name}`}>
                                    ×
                                  </Button>
                                </Td>
                              </Tr>
                            ))}
                            {repo.charts.length === 0 && (
                              <Tr><Td colSpan={4}>No charts added yet.</Td></Tr>
                            )}
                          </Tbody>
                        </Table>
                        <Button variant="link" size="sm" isInline onClick={() => addHelmChart(repoIdx)} style={{ marginTop: 8 }}>
                          + Add chart
                        </Button>
                      </CardBody>
                    </Card>
                  ))}

                  {helmRepos.length === 0 && (
                    <p>No Helm repositories configured yet.</p>
                  )}

                  <Flex style={{ marginTop: 8 }}>
                    <FlexItem>
                      <Button variant="secondary" onClick={addHelmRepo}>
                        + Add repository
                      </Button>
                    </FlexItem>
                    <FlexItem>
                      <Button
                        variant="primary"
                        onClick={saveHelmRepos}
                        isDisabled={!helmDirty || helmSaving}
                        isLoading={helmSaving}
                      >
                        Save
                      </Button>
                    </FlexItem>
                  </Flex>
                </>
              )}
            </CardBody>
          </Card>
        )}

        {activeTab === 'additional' && (
          <Card>
            <CardTitle>Additional images</CardTitle>
            <CardBody>
              <p>
                Individual images mirrored as-is, in addition to releases and operator
                catalogs. <code className="mirror-mono">Target repo</code> and{' '}
                <code className="mirror-mono">target tag</code> are optional overrides for
                where the image lands in the target registry.
              </p>
              {additionalError && (
                <Alert variant="danger" title="Failed to load or save additional images" isInline style={{ marginBottom: 16 }}>
                  {additionalError}
                </Alert>
              )}
              {additionalLoading ? (
                <Spinner size="md" />
              ) : (
                <>
                  <Table aria-label="Additional images" variant="compact">
                    <Thead>
                      <Tr><Th>Name</Th><Th>Target repo</Th><Th>Target tag</Th><Th screenReaderText="Actions" /></Tr>
                    </Thead>
                    <Tbody>
                      {additionalImages.map((img, idx) => (
                        <Tr key={idx}>
                          <Td dataLabel="Name">
                            <TextInput
                              aria-label="Image name"
                              placeholder="e.g. quay.io/org/repo:tag"
                              value={img.name}
                              onChange={(_e, v) => updateAdditionalImage(idx, 'name', v)}
                            />
                          </Td>
                          <Td dataLabel="Target repo">
                            <TextInput
                              aria-label="Target repo"
                              placeholder="(default: same path)"
                              value={img.targetRepo ?? ''}
                              onChange={(_e, v) => updateAdditionalImage(idx, 'targetRepo', v)}
                            />
                          </Td>
                          <Td dataLabel="Target tag">
                            <TextInput
                              aria-label="Target tag"
                              placeholder="(default: same tag)"
                              value={img.targetTag ?? ''}
                              onChange={(_e, v) => updateAdditionalImage(idx, 'targetTag', v)}
                            />
                          </Td>
                          <Td dataLabel="Actions">
                            <Button variant="plain" size="sm" onClick={() => removeAdditionalImage(idx)} aria-label={`Remove image ${img.name}`}>
                              ×
                            </Button>
                          </Td>
                        </Tr>
                      ))}
                      {additionalImages.length === 0 && (
                        <Tr><Td colSpan={4}>No additional images configured.</Td></Tr>
                      )}
                    </Tbody>
                  </Table>

                  <Flex style={{ marginTop: 16 }}>
                    <FlexItem>
                      <Button variant="secondary" onClick={addAdditionalImage}>
                        + Add image
                      </Button>
                    </FlexItem>
                    <FlexItem>
                      <Button
                        variant="primary"
                        onClick={saveAdditionalImages}
                        isDisabled={!additionalDirty || additionalSaving}
                        isLoading={additionalSaving}
                      >
                        Save
                      </Button>
                    </FlexItem>
                  </Flex>
                </>
              )}
            </CardBody>
          </Card>
        )}

        {activeTab === 'blocked' && (
          <Card>
            <CardTitle>Blocked images</CardTitle>
            <CardBody>
              <p>
                Images matching a blocked name are excluded from mirroring across all
                content types (releases, operator catalogs, additional images).
                Literal rules match the repository path across registries. A tag or digest narrows a literal rule
                (e.g. <code className="mirror-mono">redhat/postgresql-operator-bundle</code>).
              </p>
              {blockedError && (
                <Alert variant="danger" title="Failed to load or save blocked images" isInline style={{ marginBottom: 16 }}>
                  {blockedError}
                </Alert>
              )}
              {blockedLoading ? (
                <Spinner size="md" />
              ) : (
                <>
                  <Flex style={{ marginBottom: 16 }} alignItems={{ default: 'alignItemsFlexEnd' }}>
                    <FlexItem grow={{ default: 'grow' }}>
                      <TextInput
                        aria-label="Image name to block"
                        placeholder="e.g. quay.io/org/repo"
                        value={newBlockedName}
                        onChange={(_e, v) => setNewBlockedName(v)}
                        onKeyDown={(e) => { if (e.key === 'Enter') addBlockedImage(); }}
                      />
                    </FlexItem>
                    <FlexItem>
                      <Button variant="secondary" onClick={addBlockedImage} isDisabled={!newBlockedName.trim()}>
                        Add
                      </Button>
                    </FlexItem>
                  </Flex>

                  <Table aria-label="Blocked images" variant="compact">
                    <Thead>
                      <Tr><Th>Name</Th><Th screenReaderText="Actions" /></Tr>
                    </Thead>
                    <Tbody>
                      {blockedImages.map((name) => (
                        <Tr key={name}>
                          <Td dataLabel="Name"><code className="mirror-mono">{name}</code></Td>
                          <Td dataLabel="Actions">
                            <Button variant="plain" size="sm" onClick={() => removeBlockedImage(name)} aria-label={`Remove ${name}`}>
                              ×
                            </Button>
                          </Td>
                        </Tr>
                      ))}
                      {blockedImages.length === 0 && (
                        <Tr><Td colSpan={2}>No blocked images configured.</Td></Tr>
                      )}
                    </Tbody>
                  </Table>

                  <FormGroup label="Regular expressions (one per line, matched against the full source including registry)" fieldId="blocked-image-regex">
                    <TextArea id="blocked-image-regex" aria-label="Regular expression exclusions"
                      value={regexPatterns.join('\n')} placeholder={'^quay\\.io/org/image:old-'}
                      onChange={(_e, value) => { setRegexPatterns(value.split('\n')); setBlockedDirty(true); }} />
                  </FormGroup>
                  <Button
                    variant="primary"
                    style={{ marginTop: 16 }}
                    onClick={saveBlockedImages}
                    isDisabled={!rulesLoaded || !blockedDirty || blockedSaving}
                    isLoading={blockedSaving}
                  >
                    Save
                  </Button>
                </>
              )}
            </CardBody>
          </Card>
        )}
      </PageSection>

      <ConfirmationModal
        isOpen={forceResyncOpen}
        onClose={() => setForceResyncOpen(false)}
        title="Force resync this ImageSet?"
        footer={
          <div className="mirror-modal-actions">
            <Button variant="warning" onClick={confirmForceResync} isLoading={forceResyncing}>
              Force Resync
            </Button>
            <Button variant="link" onClick={() => setForceResyncOpen(false)}>Cancel</Button>
          </div>
        }
      >
        <p>
          This resets every image in <strong>{imageSetName}</strong> back to Pending —
          including ones already mirrored — so all of them are re-verified and
          re-transferred to the target registry, regardless of their current state.
          Unlike Recollect, this also transfers images already marked as mirrored.
          Use it to recover from target-registry data loss or suspected corruption
          of mirrored content.
        </p>
      </ConfirmationModal>
    </>
  );
};
