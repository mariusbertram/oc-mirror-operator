import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  Button,
  Card,
  CardBody,
  CardTitle,
  Checkbox,
  Flex,
  FlexItem,
  FormGroup,
  FormSelect,
  FormSelectOption,
  Label,
  Switch,
  Tab,
  Tabs,
  TabTitleText,
  TextArea,
  TextInput,
} from '@patternfly/react-core';
import { Table, Thead, Tr, Th, Tbody, Td } from '@patternfly/react-table';
import { getOcpChannels } from '../api/client';
import type {
  AdditionalImageEntry,
  ChannelConstraint,
  HelmChart,
  HelmRepository,
  MirrorExportIncludePackage,
  MirrorExportMirrorSpec,
  MirrorExportOperator,
  OcpChannelEntry,
  ReleaseChannel,
} from '../api/types';
import { RELEASE_ARCHITECTURES } from '../constants/architectures';

const FALLBACK_CHANNELS: OcpChannelEntry[] = (() => {
  const types = ['stable', 'fast', 'eus', 'candidate'];
  const versions = ['4.14', '4.15', '4.16', '4.17', '4.18', '4.19', '4.20', '4.21'];
  const result: OcpChannelEntry[] = [];
  for (const ver of versions) {
    const minor = parseInt(ver.split('.')[1], 10);
    for (const t of types) {
      if (t === 'eus' && minor % 2 !== 0) continue;
      result.push({ name: `${t}-${ver}`, type: 'ocp', version: ver });
    }
  }
  return result;
})();

export interface MirrorContentEditorProps {
  value: MirrorExportMirrorSpec;
  onChange: (next: MirrorExportMirrorSpec) => void;
  disabled?: boolean;
}

const PackageChannelsInput: React.FC<{
  pkgName: string;
  channels: ChannelConstraint[] | undefined;
  disabled: boolean;
  onChange: (next: ChannelConstraint[]) => void;
}> = ({ pkgName, channels, disabled, onChange }) => {
  const canonical = (channels ?? []).map((c) => c.name).join(', ');
  const [raw, setRaw] = useState(canonical);
  const [focused, setFocused] = useState(false);
  const preservedRef = useRef<Map<string, ChannelConstraint>>(new Map());

  useEffect(() => {
    for (const ch of channels ?? []) {
      if (ch.minVersion || ch.maxVersion) {
        preservedRef.current.set(ch.name, ch);
      }
    }
  }, [channels]);

  useEffect(() => {
    if (!focused) {
      setRaw(canonical);
    }
  }, [canonical, focused]);

  const handleChange = (_e: React.FormEvent<HTMLInputElement>, v: string) => {
    setRaw(v);
    const currentByName = new Map((channels ?? []).map((c) => [c.name, c]));
    const seen = new Set<string>();
    const next: ChannelConstraint[] = [];
    for (const part of v.split(',')) {
      const name = part.trim();
      if (!name || seen.has(name)) continue;
      seen.add(name);
      const prev = currentByName.get(name) ?? preservedRef.current.get(name);
      next.push(prev ? { ...prev, name } : { name });
    }
    onChange(next);
  };

  return (
    <TextInput
      aria-label={`Channels for ${pkgName}`}
      placeholder="(default channel)"
      isDisabled={disabled}
      value={raw}
      onFocus={() => setFocused(true)}
      onBlur={() => {
        setFocused(false);
        setRaw(canonical);
      }}
      onChange={handleChange}
    />
  );
};

/**
 * Shared ImageSet / MirrorExport `spec.mirror` editor covering Releases,
 * Operators (with optional package filters), Helm charts, Additional Images,
 * and Blocked Images (literal and regex).
 */
export const MirrorContentEditor: React.FC<MirrorContentEditorProps> = ({
  value,
  onChange,
  disabled = false,
}) => {
  const [sectionTab, setSectionTab] = useState<string | number>('releases');
  const [availableChannels, setAvailableChannels] = useState<OcpChannelEntry[]>(FALLBACK_CHANNELS);
  const [selectedChannelToAdd, setSelectedChannelToAdd] = useState('stable-4.18');
  const [customChannelName, setCustomChannelName] = useState('');
  const [newBlockedLiteral, setNewBlockedLiteral] = useState('');
  const [newPackageInputs, setNewPackageInputs] = useState<Record<number, string>>({});

  useEffect(() => {
    let active = true;
    getOcpChannels()
      .then((entries) => {
        if (active && entries.length > 0) {
          setAvailableChannels(entries);
        }
      })
      .catch(() => {
        /* keep fallback list */
      });
    return () => { active = false; };
  }, []);

  const platform = value.platform ?? {};
  const channels = platform.channels ?? [];
  const releaseArchs = useMemo(() => value.platform?.architectures ?? [], [value.platform?.architectures]);
  const operators = value.operators ?? [];
  const helmRepos = value.helm?.repositories ?? [];
  const additionalImages = value.additionalImages ?? [];
  const blockedAll = useMemo(() => value.blockedImages ?? [], [value.blockedImages]);

  const literalBlocked = useMemo(
    () => blockedAll.filter((b) => b.matchMode !== 'Regex').map((b) => b.name),
    [blockedAll],
  );
  const regexBlocked = useMemo(
    () => blockedAll.filter((b) => b.matchMode === 'Regex').map((b) => b.name),
    [blockedAll],
  );

  const releaseArchOptions = useMemo(
    () => [
      ...RELEASE_ARCHITECTURES,
      ...releaseArchs.filter((a) => !(RELEASE_ARCHITECTURES as readonly string[]).includes(a)),
    ],
    [releaseArchs],
  );

  const updatePlatform = (patch: Partial<NonNullable<MirrorExportMirrorSpec['platform']>>) => {
    onChange({
      ...value,
      platform: {
        ...platform,
        ...patch,
      },
    });
  };

  const addReleaseChannel = (name: string, type = 'ocp') => {
    const trimmed = name.trim();
    if (!trimmed || channels.some((c) => c.name === trimmed)) return;
    updatePlatform({ channels: [...channels, { name: trimmed, type }] });
  };

  const updateReleaseChannel = (idx: number, patch: Partial<ReleaseChannel>) => {
    updatePlatform({
      channels: channels.map((ch, i) => (i === idx ? { ...ch, ...patch } : ch)),
    });
  };

  const removeReleaseChannel = (idx: number) => {
    updatePlatform({ channels: channels.filter((_, i) => i !== idx) });
  };

  const toggleReleaseArch = (arch: string, checked: boolean) => {
    const next = checked
      ? (releaseArchs.includes(arch) ? releaseArchs : [...releaseArchs, arch])
      : releaseArchs.filter((a) => a !== arch);
    updatePlatform({ architectures: next });
  };

  // --- Operators ---
  const setOperators = (next: MirrorExportOperator[]) => onChange({ ...value, operators: next });

  const addOperator = () => setOperators([...operators, { catalog: '' }]);

  const updateOperator = (idx: number, patch: Partial<MirrorExportOperator>) => {
    setOperators(operators.map((op, i) => (i === idx ? { ...op, ...patch } : op)));
  };

  const removeOperator = (idx: number) => {
    setOperators(operators.filter((_, i) => i !== idx));
  };

  const addOperatorPackage = (opIdx: number) => {
    const pkgName = (newPackageInputs[opIdx] ?? '').trim();
    if (!pkgName) return;
    const op = operators[opIdx];
    const existing = op.packages ?? [];
    if (existing.some((p) => p.name === pkgName)) return;
    updateOperator(opIdx, { packages: [...existing, { name: pkgName }] });
    setNewPackageInputs((prev) => ({ ...prev, [opIdx]: '' }));
  };

  const updateOperatorPackage = (opIdx: number, pkgIdx: number, patch: Partial<MirrorExportIncludePackage>) => {
    const op = operators[opIdx];
    const nextPkgs = (op.packages ?? []).map((p, i) => (i === pkgIdx ? { ...p, ...patch } : p));
    updateOperator(opIdx, { packages: nextPkgs });
  };

  const removeOperatorPackage = (opIdx: number, pkgIdx: number) => {
    const op = operators[opIdx];
    updateOperator(opIdx, { packages: (op.packages ?? []).filter((_, i) => i !== pkgIdx) });
  };

  // --- Helm ---
  const setHelmRepos = (repositories: HelmRepository[]) =>
    onChange({ ...value, helm: { ...value.helm, repositories } });

  const addHelmRepo = () => setHelmRepos([...helmRepos, { name: '', url: '', charts: [] }]);

  const removeHelmRepo = (idx: number) => setHelmRepos(helmRepos.filter((_, i) => i !== idx));

  const updateHelmRepo = (idx: number, field: 'name' | 'url', v: string) =>
    setHelmRepos(helmRepos.map((r, i) => (i === idx ? { ...r, [field]: v } : r)));

  const addHelmChart = (repoIdx: number) =>
    setHelmRepos(
      helmRepos.map((r, i) => (i === repoIdx ? { ...r, charts: [...r.charts, { name: '', version: '' }] } : r)),
    );

  const removeHelmChart = (repoIdx: number, chartIdx: number) =>
    setHelmRepos(
      helmRepos.map((r, i) => (i === repoIdx ? { ...r, charts: r.charts.filter((_, ci) => ci !== chartIdx) } : r)),
    );

  const updateHelmChart = (repoIdx: number, chartIdx: number, changes: Partial<HelmChart>) =>
    setHelmRepos(
      helmRepos.map((r, i) =>
        i === repoIdx
          ? { ...r, charts: r.charts.map((c, ci) => (ci === chartIdx ? { ...c, ...changes } : c)) }
          : r,
      ),
    );

  // --- Additional Images ---
  const setAdditionalImages = (next: AdditionalImageEntry[]) =>
    onChange({ ...value, additionalImages: next });

  const addAdditionalImage = () =>
    setAdditionalImages([...additionalImages, { name: '', targetRepo: '', targetTag: '' }]);

  const updateAdditionalImage = (idx: number, field: keyof AdditionalImageEntry, v: string) =>
    setAdditionalImages(additionalImages.map((img, i) => (i === idx ? { ...img, [field]: v } : img)));

  const removeAdditionalImage = (idx: number) =>
    setAdditionalImages(additionalImages.filter((_, i) => i !== idx));

  // --- Blocked Images ---
  const setBlockedLists = (literals: string[], regexes: string[]) => {
    const next = [
      ...literals.map((name) => ({ name, matchMode: 'Literal' as const })),
      ...regexes.map((name) => ({ name, matchMode: 'Regex' as const })),
    ];
    onChange({ ...value, blockedImages: next });
  };

  const addBlockedLiteral = () => {
    const trimmed = newBlockedLiteral.trim();
    if (!trimmed || literalBlocked.includes(trimmed)) return;
    setBlockedLists([...literalBlocked, trimmed], regexBlocked);
    setNewBlockedLiteral('');
  };

  const removeBlockedLiteral = (name: string) => {
    setBlockedLists(literalBlocked.filter((n) => n !== name), regexBlocked);
  };

  const blockedCount = literalBlocked.length + regexBlocked.filter((r) => r.trim() !== '').length;

  return (
    <div>
      <Tabs
        activeKey={sectionTab}
        onSelect={(_e, key) => setSectionTab(key)}
        style={{ marginBottom: 16 }}
      >
        <Tab
          eventKey="releases"
          title={<TabTitleText>Releases{channels.length > 0 ? ` (${channels.length})` : ''}</TabTitleText>}
        />
        <Tab
          eventKey="operators"
          title={<TabTitleText>Operators{operators.length > 0 ? ` (${operators.length})` : ''}</TabTitleText>}
        />
        <Tab
          eventKey="helm"
          title={<TabTitleText>Helm{helmRepos.length > 0 ? ` (${helmRepos.length})` : ''}</TabTitleText>}
        />
        <Tab
          eventKey="additional"
          title={<TabTitleText>Additional Images{additionalImages.length > 0 ? ` (${additionalImages.length})` : ''}</TabTitleText>}
        />
        <Tab
          eventKey="blocked"
          title={<TabTitleText>Blocked Images{blockedCount > 0 ? ` (${blockedCount})` : ''}</TabTitleText>}
        />
      </Tabs>

      {sectionTab === 'releases' && (
        <Card isPlain>
          <CardTitle>Platform releases</CardTitle>
          <CardBody>
            <Flex gap={{ default: 'gapLg' }} flexWrap={{ default: 'wrap' }} style={{ marginBottom: 16 }}>
              <FlexItem>
                <Checkbox
                  id="export-platform-graph"
                  label="Include Cincinnati graph (plans graph image in buildspec.json and UpdateService YAML)"
                  isChecked={Boolean(platform.graph)}
                  isDisabled={disabled}
                  onChange={(_e, checked) => updatePlatform({ graph: checked })}
                />
              </FlexItem>
              <FlexItem>
                <Checkbox
                  id="export-platform-kubevirt"
                  label="Include KubeVirt container disk"
                  isChecked={Boolean(platform.kubeVirtContainer)}
                  isDisabled={disabled}
                  onChange={(_e, checked) => updatePlatform({ kubeVirtContainer: checked })}
                />
              </FlexItem>
            </Flex>

            <FormGroup
              label="Release payload architectures (empty defaults to amd64)"
              role="group"
              fieldId="export-release-architectures"
              style={{ marginBottom: 16 }}
            >
              <Flex gap={{ default: 'gapMd' }} flexWrap={{ default: 'wrap' }}>
                {releaseArchOptions.map((arch) => (
                  <FlexItem key={arch}>
                    <Checkbox
                      id={`export-release-arch-${arch}`}
                      label={arch}
                      isChecked={releaseArchs.includes(arch)}
                      isDisabled={disabled}
                      onChange={(_e, checked) => toggleReleaseArch(arch, checked)}
                    />
                  </FlexItem>
                ))}
              </Flex>
            </FormGroup>

            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsFlexEnd' }} flexWrap={{ default: 'wrap' }} style={{ marginBottom: 16 }}>
              <FlexItem>
                <FormGroup label="Add OCP/OKD channel" fieldId="export-channel-select">
                  <FormSelect
                    id="export-channel-select"
                    aria-label="Select release channel"
                    value={selectedChannelToAdd}
                    isDisabled={disabled}
                    onChange={(_e, v) => setSelectedChannelToAdd(v)}
                    style={{ minWidth: 220 }}
                  >
                    {availableChannels.map((ch) => (
                      <FormSelectOption key={`${ch.type}-${ch.name}`} value={ch.name} label={`${ch.name} (${ch.type})`} />
                    ))}
                  </FormSelect>
                </FormGroup>
              </FlexItem>
              <FlexItem>
                <Button
                  variant="secondary"
                  isDisabled={disabled || !selectedChannelToAdd || channels.some((c) => c.name === selectedChannelToAdd)}
                  onClick={() => {
                    const found = availableChannels.find((c) => c.name === selectedChannelToAdd);
                    addReleaseChannel(selectedChannelToAdd, found?.type ?? 'ocp');
                  }}
                >
                  + Add selected
                </Button>
              </FlexItem>
              <FlexItem>
                <FormGroup label="Or custom channel name" fieldId="export-custom-channel">
                  <TextInput
                    id="export-custom-channel"
                    aria-label="Custom release channel"
                    placeholder="e.g. stable-4.18"
                    value={customChannelName}
                    isDisabled={disabled}
                    onChange={(_e, v) => setCustomChannelName(v)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault();
                        addReleaseChannel(customChannelName, 'ocp');
                        setCustomChannelName('');
                      }
                    }}
                  />
                </FormGroup>
              </FlexItem>
              <FlexItem>
                <Button
                  variant="secondary"
                  isDisabled={disabled || !customChannelName.trim()}
                  onClick={() => {
                    addReleaseChannel(customChannelName, 'ocp');
                    setCustomChannelName('');
                  }}
                >
                  + Add custom
                </Button>
              </FlexItem>
            </Flex>

            <Table aria-label="Release channels" variant="compact">
              <Thead>
                <Tr>
                  <Th>Channel</Th>
                  <Th>Type</Th>
                  <Th>Min version</Th>
                  <Th>Max version</Th>
                  <Th>Options</Th>
                  <Th screenReaderText="Actions" />
                </Tr>
              </Thead>
              <Tbody>
                {channels.map((ch, idx) => (
                  <Tr key={idx}>
                    <Td dataLabel="Channel">
                      <TextInput
                        aria-label={`Channel name ${idx + 1}`}
                        value={ch.name}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateReleaseChannel(idx, { name: v })}
                      />
                    </Td>
                    <Td dataLabel="Type">
                      <FormSelect
                        aria-label={`Channel type ${ch.name}`}
                        value={ch.type || 'ocp'}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateReleaseChannel(idx, { type: v })}
                      >
                        <FormSelectOption value="ocp" label="ocp" />
                        <FormSelectOption value="okd" label="okd" />
                      </FormSelect>
                    </Td>
                    <Td dataLabel="Min version">
                      <TextInput
                        aria-label={`Min version ${ch.name}`}
                        placeholder="e.g. 4.18.1"
                        value={ch.minVersion ?? ''}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateReleaseChannel(idx, { minVersion: v })}
                      />
                    </Td>
                    <Td dataLabel="Max version">
                      <TextInput
                        aria-label={`Max version ${ch.name}`}
                        placeholder="e.g. 4.18.5"
                        value={ch.maxVersion ?? ''}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateReleaseChannel(idx, { maxVersion: v })}
                      />
                    </Td>
                    <Td dataLabel="Options">
                      <Flex direction={{ default: 'column' }} gap={{ default: 'gapXs' }}>
                        <FlexItem>
                          <Checkbox
                            id={`ch-shortest-${idx}`}
                            label="Shortest path"
                            isChecked={Boolean(ch.shortestPath)}
                            isDisabled={disabled}
                            onChange={(_e, checked) => updateReleaseChannel(idx, { shortestPath: checked })}
                          />
                        </FlexItem>
                        <FlexItem>
                          <Checkbox
                            id={`ch-full-${idx}`}
                            label="Full channel"
                            isChecked={Boolean(ch.full)}
                            isDisabled={disabled}
                            onChange={(_e, checked) => updateReleaseChannel(idx, { full: checked })}
                          />
                        </FlexItem>
                        <FlexItem>
                          <Checkbox
                            id={`ch-skipsig-${idx}`}
                            label="Skip signature verification"
                            isChecked={Boolean(ch.skipSignatureVerification)}
                            isDisabled={disabled}
                            onChange={(_e, checked) => updateReleaseChannel(idx, { skipSignatureVerification: checked })}
                          />
                        </FlexItem>
                      </Flex>
                    </Td>
                    <Td dataLabel="Actions">
                      <Button
                        variant="plain"
                        size="sm"
                        isDisabled={disabled}
                        onClick={() => removeReleaseChannel(idx)}
                        aria-label={`Remove channel ${ch.name}`}
                      >
                        ×
                      </Button>
                    </Td>
                  </Tr>
                ))}
                {channels.length === 0 && (
                  <Tr><Td colSpan={6}>No release channels configured.</Td></Tr>
                )}
              </Tbody>
            </Table>
          </CardBody>
        </Card>
      )}

      {sectionTab === 'operators' && (
        <Card isPlain>
          <CardTitle>Operator catalogs</CardTitle>
          <CardBody>
            <p style={{ marginBottom: 12 }}>
              Specify operator index images and optional package filters. Filtered catalog overlays are planned
              in <code className="mirror-mono">buildspec.json</code> and referenced by generated{' '}
              <code className="mirror-mono">CatalogSource</code> / <code className="mirror-mono">ClusterCatalog</code> manifests.
            </p>
            {operators.map((op, opIdx) => (
              <Card key={opIdx} isCompact style={{ marginBottom: 16 }}>
                <CardBody>
                  <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsFlexEnd' }} flexWrap={{ default: 'wrap' }}>
                    <FlexItem grow={{ default: 'grow' }}>
                      <FormGroup label="Catalog image" fieldId={`export-op-catalog-${opIdx}`} isRequired>
                        <TextInput
                          id={`export-op-catalog-${opIdx}`}
                          aria-label={`Catalog image ${opIdx + 1}`}
                          placeholder="e.g. registry.redhat.io/redhat/redhat-operator-index:v4.18"
                          value={op.catalog}
                          isDisabled={disabled}
                          onChange={(_e, v) => updateOperator(opIdx, { catalog: v })}
                        />
                      </FormGroup>
                    </FlexItem>
                    <FlexItem>
                      <FormGroup label="Target catalog" fieldId={`export-op-target-${opIdx}`}>
                        <TextInput
                          id={`export-op-target-${opIdx}`}
                          aria-label={`Target catalog ${opIdx + 1}`}
                          placeholder="(default)"
                          value={op.targetCatalog ?? ''}
                          isDisabled={disabled}
                          onChange={(_e, v) => updateOperator(opIdx, { targetCatalog: v })}
                        />
                      </FormGroup>
                    </FlexItem>
                    <FlexItem>
                      <FormGroup label="Target tag" fieldId={`export-op-tag-${opIdx}`}>
                        <TextInput
                          id={`export-op-tag-${opIdx}`}
                          aria-label={`Target tag ${opIdx + 1}`}
                          placeholder="(default)"
                          value={op.targetTag ?? ''}
                          isDisabled={disabled}
                          onChange={(_e, v) => updateOperator(opIdx, { targetTag: v })}
                        />
                      </FormGroup>
                    </FlexItem>
                    <FlexItem>
                      <Button
                        variant="plain"
                        isDisabled={disabled}
                        onClick={() => removeOperator(opIdx)}
                        aria-label={`Remove catalog ${op.catalog || opIdx + 1}`}
                      >
                        ×
                      </Button>
                    </FlexItem>
                  </Flex>

                  <Flex gap={{ default: 'gapLg' }} alignItems={{ default: 'alignItemsCenter' }} style={{ marginTop: 12 }}>
                    <FlexItem>
                      <Switch
                        id={`export-op-full-${opIdx}`}
                        label="Include full catalog"
                        isChecked={Boolean(op.full)}
                        isDisabled={disabled}
                        onChange={(_e, checked) => updateOperator(opIdx, { full: checked })}
                      />
                    </FlexItem>
                    <FlexItem>
                      <Switch
                        id={`export-op-skipdeps-${opIdx}`}
                        label="Skip dependencies"
                        isChecked={Boolean(op.skipDependencies)}
                        isDisabled={disabled}
                        onChange={(_e, checked) => updateOperator(opIdx, { skipDependencies: checked })}
                      />
                    </FlexItem>
                    {op.catalogSource && (
                      <FlexItem>
                        <Label isCompact color="blue">CatalogSource options preserved</Label>
                      </FlexItem>
                    )}
                    {op.signatureVerification && (
                      <FlexItem>
                        <Label isCompact color="purple">Signature verification preserved</Label>
                      </FlexItem>
                    )}
                  </Flex>

                  {!op.full && (
                    <div style={{ marginTop: 12 }}>
                      <FormGroup label="Included packages (optional; empty resolves full catalog)" fieldId={`export-op-pkg-add-${opIdx}`}>
                        <Flex gap={{ default: 'gapSm' }} style={{ marginBottom: 8 }}>
                          <FlexItem grow={{ default: 'grow' }}>
                            <TextInput
                              id={`export-op-pkg-add-${opIdx}`}
                              aria-label={`Add package for catalog ${opIdx + 1}`}
                              placeholder="Package name, e.g. web-terminal"
                              value={newPackageInputs[opIdx] ?? ''}
                              isDisabled={disabled}
                              onChange={(_e, v) => setNewPackageInputs((prev) => ({ ...prev, [opIdx]: v }))}
                              onKeyDown={(e) => {
                                if (e.key === 'Enter') {
                                  e.preventDefault();
                                  addOperatorPackage(opIdx);
                                }
                              }}
                            />
                          </FlexItem>
                          <FlexItem>
                            <Button
                              variant="secondary"
                              size="sm"
                              isDisabled={disabled || !(newPackageInputs[opIdx] ?? '').trim()}
                              onClick={() => addOperatorPackage(opIdx)}
                            >
                              + Add package
                            </Button>
                          </FlexItem>
                        </Flex>
                      </FormGroup>

                      {(op.packages ?? []).length > 0 && (
                        <Table aria-label={`Packages for ${op.catalog || opIdx + 1}`} variant="compact">
                          <Thead>
                            <Tr>
                              <Th>Package</Th>
                              <Th>Channels (comma-separated)</Th>
                              <Th>Min version</Th>
                              <Th>Max version</Th>
                              <Th screenReaderText="Actions" />
                            </Tr>
                          </Thead>
                          <Tbody>
                            {(op.packages ?? []).map((pkg, pkgIdx) => {
                              const hasBundles = Boolean(pkg.bundles && pkg.bundles.length > 0);
                              return (
                                <Tr key={`${pkg.name}-${pkgIdx}`}>
                                  <Td dataLabel="Package">
                                    <code className="mirror-mono">{pkg.name}</code>
                                    {hasBundles && (
                                      <div>
                                        <Label isCompact color="blue">{pkg.bundles!.length} bundle(s) pinned</Label>
                                      </div>
                                    )}
                                  </Td>
                                  <Td dataLabel="Channels">
                                    <PackageChannelsInput
                                      pkgName={pkg.name}
                                      channels={pkg.channels}
                                      disabled={disabled || hasBundles}
                                      onChange={(nextChannels) =>
                                        updateOperatorPackage(opIdx, pkgIdx, { channels: nextChannels })
                                      }
                                    />
                                  </Td>
                                  <Td dataLabel="Min version">
                                    <TextInput
                                      aria-label={`Min version for ${pkg.name}`}
                                      placeholder="(none)"
                                      isDisabled={disabled || hasBundles}
                                      value={pkg.minVersion ?? ''}
                                      onChange={(_e, v) => updateOperatorPackage(opIdx, pkgIdx, { minVersion: v })}
                                    />
                                  </Td>
                                  <Td dataLabel="Max version">
                                    <TextInput
                                      aria-label={`Max version for ${pkg.name}`}
                                      placeholder="(none)"
                                      isDisabled={disabled || hasBundles}
                                      value={pkg.maxVersion ?? ''}
                                      onChange={(_e, v) => updateOperatorPackage(opIdx, pkgIdx, { maxVersion: v })}
                                    />
                                  </Td>
                                  <Td dataLabel="Actions">
                                    <Button
                                      variant="plain"
                                      size="sm"
                                      isDisabled={disabled}
                                      onClick={() => removeOperatorPackage(opIdx, pkgIdx)}
                                      aria-label={`Remove package ${pkg.name}`}
                                    >
                                      ×
                                    </Button>
                                  </Td>
                                </Tr>
                              );
                            })}
                          </Tbody>
                        </Table>
                      )}
                    </div>
                  )}
                </CardBody>
              </Card>
            ))}

            {operators.length === 0 && (
              <p style={{ marginBottom: 12 }}>No operator catalogs configured.</p>
            )}
            <Button variant="secondary" isDisabled={disabled} onClick={addOperator}>
              + Add catalog
            </Button>
          </CardBody>
        </Card>
      )}

      {sectionTab === 'helm' && (
        <Card isPlain>
          <CardTitle>Helm chart repositories</CardTitle>
          <CardBody>
            <p style={{ marginBottom: 12 }}>
              Charts are downloaded, rendered, and scanned for container image references. Enter one
              brace-enclosed Kubernetes JSONPath per line in additional image paths, for example{' '}
              <code className="mirror-mono">{'{.spec.workers[*].image}'}</code>.
            </p>
            {helmRepos.map((repo, repoIdx) => (
              <Card key={repoIdx} isCompact style={{ marginBottom: 16 }}>
                <CardBody>
                  <Flex style={{ marginBottom: 8 }} alignItems={{ default: 'alignItemsFlexEnd' }} gap={{ default: 'gapSm' }}>
                    <FlexItem>
                      <TextInput
                        aria-label="Repository name"
                        placeholder="Repository name"
                        value={repo.name}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateHelmRepo(repoIdx, 'name', v)}
                        style={{ width: 180 }}
                      />
                    </FlexItem>
                    <FlexItem grow={{ default: 'grow' }}>
                      <TextInput
                        aria-label="Repository URL"
                        placeholder="https://charts.example.com"
                        value={repo.url}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateHelmRepo(repoIdx, 'url', v)}
                      />
                    </FlexItem>
                    <FlexItem>
                      <Button
                        variant="plain"
                        isDisabled={disabled}
                        onClick={() => removeHelmRepo(repoIdx)}
                        aria-label={`Remove repository ${repo.name || repoIdx + 1}`}
                      >
                        ×
                      </Button>
                    </FlexItem>
                  </Flex>

                  <Table aria-label={`Charts for ${repo.name || repoIdx + 1}`} variant="compact">
                    <Thead>
                      <Tr>
                        <Th>Chart name</Th>
                        <Th>Version</Th>
                        <Th>Additional image paths</Th>
                        <Th screenReaderText="Actions" />
                      </Tr>
                    </Thead>
                    <Tbody>
                      {repo.charts.map((chart, chartIdx) => (
                        <Tr key={chartIdx}>
                          <Td dataLabel="Chart name">
                            <TextInput
                              aria-label="Chart name"
                              value={chart.name}
                              isDisabled={disabled}
                              onChange={(_e, v) => updateHelmChart(repoIdx, chartIdx, { name: v })}
                            />
                          </Td>
                          <Td dataLabel="Version">
                            <TextInput
                              aria-label="Chart version"
                              placeholder="latest"
                              value={chart.version ?? ''}
                              isDisabled={disabled}
                              onChange={(_e, v) => updateHelmChart(repoIdx, chartIdx, { version: v })}
                            />
                          </Td>
                          <Td dataLabel="Additional image paths">
                            <TextArea
                              aria-label={`Additional image paths for ${chart.name || 'chart'}`}
                              placeholder="{.spec.workers[*].image}"
                              rows={2}
                              resizeOrientation="vertical"
                              isDisabled={disabled}
                              value={(chart.imagePaths ?? []).join('\n')}
                              onChange={(_e, v) => updateHelmChart(repoIdx, chartIdx, {
                                imagePaths: v ? v.split('\n') : undefined,
                              })}
                            />
                          </Td>
                          <Td dataLabel="Actions">
                            <Button
                              variant="plain"
                              size="sm"
                              isDisabled={disabled}
                              onClick={() => removeHelmChart(repoIdx, chartIdx)}
                              aria-label={`Remove chart ${chart.name || chartIdx + 1}`}
                            >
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
                  <Button
                    variant="link"
                    size="sm"
                    isInline
                    isDisabled={disabled}
                    onClick={() => addHelmChart(repoIdx)}
                    style={{ marginTop: 8 }}
                  >
                    + Add chart
                  </Button>
                </CardBody>
              </Card>
            ))}

            {helmRepos.length === 0 && (
              <p style={{ marginBottom: 12 }}>No Helm repositories configured.</p>
            )}
            <Button variant="secondary" isDisabled={disabled} onClick={addHelmRepo}>
              + Add repository
            </Button>
          </CardBody>
        </Card>
      )}

      {sectionTab === 'additional' && (
        <Card isPlain>
          <CardTitle>Additional images</CardTitle>
          <CardBody>
            <p style={{ marginBottom: 12 }}>
              Individual images resolved into <code className="mirror-mono">manifest.json</code> with optional
              destination repository and tag overrides.
            </p>
            <Table aria-label="Additional images" variant="compact">
              <Thead>
                <Tr>
                  <Th>Image reference</Th>
                  <Th>Target repo</Th>
                  <Th>Target tag</Th>
                  <Th screenReaderText="Actions" />
                </Tr>
              </Thead>
              <Tbody>
                {additionalImages.map((img, idx) => (
                  <Tr key={idx}>
                    <Td dataLabel="Image reference">
                      <TextInput
                        aria-label="Image name"
                        placeholder="e.g. quay.io/org/repo:tag"
                        value={img.name}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateAdditionalImage(idx, 'name', v)}
                      />
                    </Td>
                    <Td dataLabel="Target repo">
                      <TextInput
                        aria-label="Target repo"
                        placeholder="(default: same path)"
                        value={img.targetRepo ?? ''}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateAdditionalImage(idx, 'targetRepo', v)}
                      />
                    </Td>
                    <Td dataLabel="Target tag">
                      <TextInput
                        aria-label="Target tag"
                        placeholder="(default: same tag)"
                        value={img.targetTag ?? ''}
                        isDisabled={disabled}
                        onChange={(_e, v) => updateAdditionalImage(idx, 'targetTag', v)}
                      />
                    </Td>
                    <Td dataLabel="Actions">
                      <Button
                        variant="plain"
                        size="sm"
                        isDisabled={disabled}
                        onClick={() => removeAdditionalImage(idx)}
                        aria-label={`Remove image ${img.name || idx + 1}`}
                      >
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
            <Button variant="secondary" isDisabled={disabled} onClick={addAdditionalImage} style={{ marginTop: 12 }}>
              + Add image
            </Button>
          </CardBody>
        </Card>
      )}

      {sectionTab === 'blocked' && (
        <Card isPlain>
          <CardTitle>Blocked images</CardTitle>
          <CardBody>
            <p style={{ marginBottom: 12 }}>
              Images matching a literal name or regular expression are excluded from the resolved manifest
              across releases, operator catalogs, Helm charts, and additional images.
            </p>
            <Flex style={{ marginBottom: 12 }} gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsFlexEnd' }}>
              <FlexItem grow={{ default: 'grow' }}>
                <TextInput
                  aria-label="Image name to block"
                  placeholder="e.g. quay.io/org/repo"
                  value={newBlockedLiteral}
                  isDisabled={disabled}
                  onChange={(_e, v) => setNewBlockedLiteral(v)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      e.preventDefault();
                      addBlockedLiteral();
                    }
                  }}
                />
              </FlexItem>
              <FlexItem>
                <Button variant="secondary" isDisabled={disabled || !newBlockedLiteral.trim()} onClick={addBlockedLiteral}>
                  Add
                </Button>
              </FlexItem>
            </Flex>

            <Table aria-label="Blocked images" variant="compact" style={{ marginBottom: 16 }}>
              <Thead>
                <Tr><Th>Literal rule</Th><Th screenReaderText="Actions" /></Tr>
              </Thead>
              <Tbody>
                {literalBlocked.map((name) => (
                  <Tr key={name}>
                    <Td dataLabel="Literal rule"><code className="mirror-mono">{name}</code></Td>
                    <Td dataLabel="Actions">
                      <Button
                        variant="plain"
                        size="sm"
                        isDisabled={disabled}
                        onClick={() => removeBlockedLiteral(name)}
                        aria-label={`Remove ${name}`}
                      >
                        ×
                      </Button>
                    </Td>
                  </Tr>
                ))}
                {literalBlocked.length === 0 && (
                  <Tr><Td colSpan={2}>No literal blocked images configured.</Td></Tr>
                )}
              </Tbody>
            </Table>

            <FormGroup
              label="Regular expressions (one per line, matched against the full source reference)"
              fieldId="export-blocked-regex"
            >
              <TextArea
                id="export-blocked-regex"
                aria-label="Regular expression exclusions"
                rows={3}
                resizeOrientation="vertical"
                isDisabled={disabled}
                placeholder={'^quay\\.io/org/image:old-'}
                value={regexBlocked.join('\n')}
                onChange={(_e, v) => setBlockedLists(literalBlocked, v ? v.split('\n') : [])}
              />
            </FormGroup>
          </CardBody>
        </Card>
      )}
    </div>
  );
};
