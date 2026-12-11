import React, { useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Card,
  CardBody,
  CardTitle,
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
  TextArea,
  TextInput,
  Title,
} from '@patternfly/react-core';
import { patchMirrorTargetSpec } from '../../api/client';
import type { MirrorTargetSpecWire, PodConfigWire, TolerationWire } from '../../api/types';

interface TolerationDraft {
  key: string;
  operator: string;
  value: string;
  effect: string;
  tolerationSeconds: string;
}

function formatNodeSelector(ns?: Record<string, string> | null): string {
  if (!ns) return '';
  return Object.entries(ns)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
    .join('\n');
}

function parseNodeSelector(text: string): { map: Record<string, string> | null; error: string | null } {
  const lines = text
    .split('\n')
    .map((l) => l.trim())
    .filter(Boolean);
  if (lines.length === 0) return { map: null, error: null };
  const result: Record<string, string> = {};
  for (const line of lines) {
    const idx = line.indexOf('=');
    const key = (idx >= 0 ? line.slice(0, idx) : line).trim();
    const val = (idx >= 0 ? line.slice(idx + 1) : '').trim();
    if (!key) {
      return { map: null, error: `Invalid nodeSelector line "${line}": key must be non-empty.` };
    }
    result[key] = val;
  }
  return { map: result, error: null };
}

function toTolerationDrafts(tols?: TolerationWire[] | null): TolerationDraft[] {
  if (!tols || tols.length === 0) return [];
  return tols.map((t) => ({
    key: t.key ?? '',
    operator: t.operator ?? 'Equal',
    value: t.value ?? '',
    effect: t.effect ?? '',
    tolerationSeconds: t.tolerationSeconds !== undefined ? String(t.tolerationSeconds) : '',
  }));
}

function buildPodConfigPayload(
  reqCpu: string,
  reqMem: string,
  limCpu: string,
  limMem: string,
  nodeSelectorText: string,
  tolerations: TolerationDraft[],
): { payload: PodConfigWire | null; error: string | null } {
  const nsParsed = parseNodeSelector(nodeSelectorText);
  if (nsParsed.error) return { payload: null, error: nsParsed.error };

  const builtTols: TolerationWire[] = [];
  for (let i = 0; i < tolerations.length; i++) {
    const t = tolerations[i];
    const op = t.operator || 'Equal';
    const val = op === 'Exists' ? '' : t.value.trim();
    const eff = t.effect;
    const entry: TolerationWire = {
      ...(t.key.trim() ? { key: t.key.trim() } : {}),
      operator: op,
      ...(val ? { value: val } : {}),
      ...(eff ? { effect: eff } : {}),
    };
    if (t.tolerationSeconds.trim() !== '') {
      const secs = Number(t.tolerationSeconds.trim());
      if (!Number.isInteger(secs) || secs < 0) {
        return { payload: null, error: `Toleration #${i + 1}: tolerationSeconds must be a non-negative integer.` };
      }
      if (eff && eff !== 'NoExecute') {
        return { payload: null, error: `Toleration #${i + 1}: tolerationSeconds is only valid with NoExecute effect.` };
      }
      entry.tolerationSeconds = secs;
    }
    builtTols.push(entry);
  }

  const req = {
    ...(reqCpu.trim() ? { cpu: reqCpu.trim() } : {}),
    ...(reqMem.trim() ? { memory: reqMem.trim() } : {}),
  };
  const lim = {
    ...(limCpu.trim() ? { cpu: limCpu.trim() } : {}),
    ...(limMem.trim() ? { memory: limMem.trim() } : {}),
  };
  const hasRes = Object.keys(req).length > 0 || Object.keys(lim).length > 0;

  return {
    payload: {
      resources: hasRes
        ? {
            ...(Object.keys(req).length > 0 ? { requests: req } : {}),
            ...(Object.keys(lim).length > 0 ? { limits: lim } : {}),
          }
        : null,
      nodeSelector: nsParsed.map,
      tolerations: builtTols.length > 0 ? builtTols : null,
    },
    error: null,
  };
}

interface PodConfigCardProps {
  idPrefix: string;
  title: string;
  description: string;
  fieldKey: 'manager' | 'worker';
  namespace: string;
  targetName: string;
  initial?: PodConfigWire | null;
  onSaved: () => void;
}

const PodConfigCard: React.FC<PodConfigCardProps> = ({
  idPrefix,
  title,
  description,
  fieldKey,
  namespace,
  targetName,
  initial,
  onSaved,
}) => {
  const [reqCpu, setReqCpu] = useState(initial?.resources?.requests?.cpu ?? '');
  const [reqMem, setReqMem] = useState(initial?.resources?.requests?.memory ?? '');
  const [limCpu, setLimCpu] = useState(initial?.resources?.limits?.cpu ?? '');
  const [limMem, setLimMem] = useState(initial?.resources?.limits?.memory ?? '');
  const [nodeSelectorText, setNodeSelectorText] = useState(formatNodeSelector(initial?.nodeSelector));
  const [tolerations, setTolerations] = useState<TolerationDraft[]>(toTolerationDrafts(initial?.tolerations));

  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  const syncFromInitial = () => {
    setReqCpu(initial?.resources?.requests?.cpu ?? '');
    setReqMem(initial?.resources?.requests?.memory ?? '');
    setLimCpu(initial?.resources?.limits?.cpu ?? '');
    setLimMem(initial?.resources?.limits?.memory ?? '');
    setNodeSelectorText(formatNodeSelector(initial?.nodeSelector));
    setTolerations(toTolerationDrafts(initial?.tolerations));
  };

  const resetForm = () => {
    syncFromInitial();
    setError(null);
    setSuccess(null);
  };

  useEffect(() => {
    syncFromInitial();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [initial]);

  const updateToleration = (idx: number, patch: Partial<TolerationDraft>) => {
    setTolerations((prev) => prev.map((t, i) => (i === idx ? { ...t, ...patch } : t)));
  };

  const addToleration = () => {
    setTolerations((prev) => [
      ...prev,
      { key: '', operator: 'Equal', value: '', effect: 'NoSchedule', tolerationSeconds: '' },
    ]);
  };

  const removeToleration = (idx: number) => {
    setTolerations((prev) => prev.filter((_, i) => i !== idx));
  };

  const save = async () => {
    const { payload, error: validationErr } = buildPodConfigPayload(
      reqCpu,
      reqMem,
      limCpu,
      limMem,
      nodeSelectorText,
      tolerations,
    );
    if (validationErr) {
      setError(validationErr);
      return;
    }
    setSaving(true);
    setError(null);
    setSuccess(null);
    try {
      await patchMirrorTargetSpec(namespace, targetName, { [fieldKey]: payload });
      setSuccess(`${title} settings saved.`);
      onSaved();
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Card>
      <CardTitle>{title}</CardTitle>
      <CardBody>
        <p style={{ marginBottom: 12 }}>{description}</p>
        {initial?.resources?.hasExtraFields && (
          <Alert
            variant="info"
            title="Additional YAML-only resource fields are configured"
            isInline
            style={{ marginBottom: 12 }}
          >
            Non-CPU/memory resource keys (such as <code className="mirror-mono">ephemeral-storage</code> or extended resources) or resource claims exist in YAML and are preserved automatically when saving.
          </Alert>
        )}
        {error && (
          <Alert variant="danger" title={`Failed to save ${title.toLowerCase()} settings`} isInline style={{ marginBottom: 12 }}>
            {error}
          </Alert>
        )}
        {success && <Alert variant="success" title={success} isInline style={{ marginBottom: 12 }} />}

        <Form onSubmit={(e) => e.preventDefault()}>
          <Title headingLevel="h4" size="md">Compute resources</Title>
          <Flex gap={{ default: 'gapMd' }}>
            <FlexItem grow={{ default: 'grow' }}>
              <FormGroup label="CPU request" fieldId={`${idPrefix}-req-cpu`}>
                <TextInput
                  id={`${idPrefix}-req-cpu`}
                  aria-label={`${title} CPU request`}
                  placeholder="e.g. 250m (unset)"
                  value={reqCpu}
                  onChange={(_e, v) => setReqCpu(v)}
                />
              </FormGroup>
            </FlexItem>
            <FlexItem grow={{ default: 'grow' }}>
              <FormGroup label="CPU limit" fieldId={`${idPrefix}-lim-cpu`}>
                <TextInput
                  id={`${idPrefix}-lim-cpu`}
                  aria-label={`${title} CPU limit`}
                  placeholder="e.g. 2 (unset)"
                  value={limCpu}
                  onChange={(_e, v) => setLimCpu(v)}
                />
              </FormGroup>
            </FlexItem>
          </Flex>

          <Flex gap={{ default: 'gapMd' }}>
            <FlexItem grow={{ default: 'grow' }}>
              <FormGroup label="Memory request" fieldId={`${idPrefix}-req-mem`}>
                <TextInput
                  id={`${idPrefix}-req-mem`}
                  aria-label={`${title} memory request`}
                  placeholder="e.g. 512Mi (unset)"
                  value={reqMem}
                  onChange={(_e, v) => setReqMem(v)}
                />
              </FormGroup>
            </FlexItem>
            <FlexItem grow={{ default: 'grow' }}>
              <FormGroup label="Memory limit" fieldId={`${idPrefix}-lim-mem`}>
                <TextInput
                  id={`${idPrefix}-lim-mem`}
                  aria-label={`${title} memory limit`}
                  placeholder="e.g. 2Gi (unset)"
                  value={limMem}
                  onChange={(_e, v) => setLimMem(v)}
                />
              </FormGroup>
            </FlexItem>
          </Flex>

          <FormGroup label="Node selector (one key=value per line)" fieldId={`${idPrefix}-nodeselector`}>
            <TextArea
              id={`${idPrefix}-nodeselector`}
              aria-label={`${title} node selector`}
              placeholder={'node-role.kubernetes.io/infra=\nworkload=mirror'}
              value={nodeSelectorText}
              onChange={(_e, v) => setNodeSelectorText(v)}
              resizeOrientation="vertical"
            />
            <FormHelperText>
              <HelperText>
                <HelperTextItem>
                  Leave empty for no node selector constraint. Use <code className="mirror-mono">key=</code> for empty label values.
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </FormGroup>

          <FormGroup label="Tolerations" fieldId={`${idPrefix}-tolerations`}>
            <Flex direction={{ default: 'column' }} gap={{ default: 'gapSm' }}>
              {tolerations.map((tol, idx) => (
                <FlexItem key={idx}>
                  <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsFlexEnd' }}>
                    <FlexItem grow={{ default: 'grow' }}>
                      <TextInput
                        aria-label={`${title} toleration ${idx + 1} key`}
                        placeholder="Key"
                        value={tol.key}
                        onChange={(_e, v) => updateToleration(idx, { key: v })}
                      />
                    </FlexItem>
                    <FlexItem>
                      <FormSelect
                        aria-label={`${title} toleration ${idx + 1} operator`}
                        value={tol.operator}
                        onChange={(_e, v) =>
                          updateToleration(idx, {
                            operator: v,
                            ...(v === 'Exists' ? { value: '' } : {}),
                          })
                        }
                      >
                        <FormSelectOption value="Equal" label="Equal" />
                        <FormSelectOption value="Exists" label="Exists" />
                      </FormSelect>
                    </FlexItem>
                    <FlexItem grow={{ default: 'grow' }}>
                      <TextInput
                        aria-label={`${title} toleration ${idx + 1} value`}
                        placeholder={tol.operator === 'Exists' ? '(unused for Exists)' : 'Value'}
                        value={tol.value}
                        isDisabled={tol.operator === 'Exists'}
                        onChange={(_e, v) => updateToleration(idx, { value: v })}
                      />
                    </FlexItem>
                    <FlexItem>
                      <FormSelect
                        aria-label={`${title} toleration ${idx + 1} effect`}
                        value={tol.effect}
                        onChange={(_e, v) =>
                          updateToleration(idx, {
                            effect: v,
                            ...(v && v !== 'NoExecute' ? { tolerationSeconds: '' } : {}),
                          })
                        }
                      >
                        <FormSelectOption value="" label="Any effect" />
                        <FormSelectOption value="NoSchedule" label="NoSchedule" />
                        <FormSelectOption value="PreferNoSchedule" label="PreferNoSchedule" />
                        <FormSelectOption value="NoExecute" label="NoExecute" />
                      </FormSelect>
                    </FlexItem>
                    <FlexItem>
                      <TextInput
                        aria-label={`${title} toleration ${idx + 1} seconds`}
                        type="number"
                        placeholder="Seconds"
                        value={tol.tolerationSeconds}
                        isDisabled={tol.effect !== '' && tol.effect !== 'NoExecute'}
                        onChange={(_e, v) => updateToleration(idx, { tolerationSeconds: v })}
                        style={{ width: 110 }}
                      />
                    </FlexItem>
                    <FlexItem>
                      <Button variant="link" isDanger size="sm" onClick={() => removeToleration(idx)}>
                        Remove
                      </Button>
                    </FlexItem>
                  </Flex>
                </FlexItem>
              ))}
              <FlexItem>
                <Button variant="secondary" size="sm" onClick={addToleration}>
                  Add toleration
                </Button>
              </FlexItem>
            </Flex>
          </FormGroup>

          <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 8 }}>
            <FlexItem>
              <Button variant="primary" onClick={save} isDisabled={saving} isLoading={saving}>
                Save {title.toLowerCase()}
              </Button>
            </FlexItem>
            <FlexItem>
              <Button variant="secondary" onClick={resetForm} isDisabled={saving}>
                Reset
              </Button>
            </FlexItem>
          </Flex>
        </Form>
      </CardBody>
    </Card>
  );
};

interface TargetSchedulingSectionProps {
  namespace: string;
  targetName: string;
  workerStorage?: MirrorTargetSpecWire['workerStorage'];
  maxRetries?: MirrorTargetSpecWire['maxRetries'];
  manager?: MirrorTargetSpecWire['manager'];
  worker?: MirrorTargetSpecWire['worker'];
  defaults?: MirrorTargetSpecWire['defaults'];
  onSaved: (section: 'storage' | 'manager' | 'worker') => void;
}

type StorageMode = 'emptyDir' | 'pvc-default' | 'pvc-named';

function deriveStorageMode(ws?: MirrorTargetSpecWire['workerStorage']): StorageMode {
  if (!ws || ws.storageClassName === undefined || ws.storageClassName === null) {
    return 'emptyDir';
  }
  return ws.storageClassName === '' ? 'pvc-default' : 'pvc-named';
}

export const TargetSchedulingSection: React.FC<TargetSchedulingSectionProps> = ({
  namespace,
  targetName,
  workerStorage,
  maxRetries: persistedMaxRetries,
  manager,
  worker,
  defaults,
  onSaved,
}) => {
  const [storageMode, setStorageMode] = useState<StorageMode>(deriveStorageMode(workerStorage));
  const [storageClassName, setStorageClassName] = useState<string>(
    workerStorage?.storageClassName ?? '',
  );
  const [bufferSize, setBufferSize] = useState<string>(workerStorage?.size ?? '');
  const [maxRetries, setMaxRetries] = useState<string>(
    persistedMaxRetries ? String(persistedMaxRetries) : '',
  );

  const [savingStorage, setSavingStorage] = useState(false);
  const [storageError, setStorageError] = useState<string | null>(null);
  const [storageSuccess, setStorageSuccess] = useState<string | null>(null);

  const syncStorageFromProps = () => {
    setStorageMode(deriveStorageMode(workerStorage));
    setStorageClassName(workerStorage?.storageClassName ?? '');
    setBufferSize(workerStorage?.size ?? '');
    setMaxRetries(persistedMaxRetries ? String(persistedMaxRetries) : '');
  };

  const resetStorage = () => {
    syncStorageFromProps();
    setStorageError(null);
    setStorageSuccess(null);
  };

  useEffect(() => {
    syncStorageFromProps();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [workerStorage, persistedMaxRetries]);

  const namedClassInvalid = storageMode === 'pvc-named' && !storageClassName.trim();
  const retriesInvalid =
    maxRetries.trim() !== '' &&
    (!Number.isInteger(Number(maxRetries.trim())) || Number(maxRetries.trim()) < 1);

  const saveStorageAndRetries = async () => {
    setSavingStorage(true);
    setStorageError(null);
    setStorageSuccess(null);
    try {
      let workerStoragePayload: MirrorTargetSpecWire['workerStorage'] = null;
      if (storageMode === 'emptyDir') {
        workerStoragePayload = bufferSize.trim() ? { size: bufferSize.trim(), storageClassName: null } : null;
      } else if (storageMode === 'pvc-default') {
        workerStoragePayload = {
          storageClassName: '',
          ...(bufferSize.trim() ? { size: bufferSize.trim() } : {}),
        };
      } else {
        workerStoragePayload = {
          storageClassName: storageClassName.trim(),
          ...(bufferSize.trim() ? { size: bufferSize.trim() } : {}),
        };
      }

      const retriesPayload = maxRetries.trim() === '' ? null : Number(maxRetries.trim());

      await patchMirrorTargetSpec(namespace, targetName, {
        workerStorage: workerStoragePayload,
        maxRetries: retriesPayload,
      });
      setStorageSuccess('Worker storage and retry settings saved.');
      onSaved('storage');
    } catch (e: unknown) {
      setStorageError(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingStorage(false);
    }
  };

  const persistedStorageLabel =
    workerStorage?.storageClassName === undefined || workerStorage?.storageClassName === null
      ? workerStorage?.size
        ? `emptyDir (${workerStorage.size})`
        : 'unset'
      : workerStorage.storageClassName === ''
        ? `PVC (cluster default StorageClass${workerStorage.size ? `, ${workerStorage.size}` : ''})`
        : `PVC (${workerStorage.storageClassName}${workerStorage.size ? `, ${workerStorage.size}` : ''})`;

  return (
    <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
      <FlexItem>
        <Card>
          <CardTitle>Worker Storage &amp; Retries</CardTitle>
          <CardBody>
            {storageError && (
              <Alert variant="danger" title="Failed to save worker storage or retry settings" isInline style={{ marginBottom: 16 }}>
                {storageError}
              </Alert>
            )}
            {storageSuccess && (
              <Alert variant="success" title={storageSuccess} isInline style={{ marginBottom: 16 }} />
            )}

            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }} style={{ marginBottom: 12 }}>
              <FlexItem>
                <span>Persisted storage: </span>
                <Label isCompact color={workerStorage ? 'blue' : 'grey'}>{persistedStorageLabel}</Label>
              </FlexItem>
              <FlexItem>
                <span>Effective default: </span>
                <Label isCompact color="green">
                  {defaults?.defaultWorkerStorageMode ?? 'emptyDir'} ({defaults?.defaultWorkerStorageSize ?? '10Gi'})
                </Label>
              </FlexItem>
              <FlexItem>
                <span>Persisted maxRetries: </span>
                <Label isCompact color={persistedMaxRetries ? 'blue' : 'grey'}>
                  {persistedMaxRetries ? String(persistedMaxRetries) : 'unset'}
                </Label>
              </FlexItem>
              <FlexItem>
                <span>Effective default retries: </span>
                <Label isCompact color="green">{defaults?.defaultMaxRetries ?? 10}</Label>
              </FlexItem>
            </Flex>

            <Form onSubmit={(e) => e.preventDefault()}>
              <FormGroup label="Blob buffer storage mode (spec.workerStorage.storageClassName)" fieldId="worker-storage-mode">
                <FormSelect
                  id="worker-storage-mode"
                  aria-label="Worker storage mode"
                  value={storageMode}
                  onChange={(_e, v) => setStorageMode(v as StorageMode)}
                >
                  <FormSelectOption value="emptyDir" label="Node-local emptyDir (storageClassName omitted)" />
                  <FormSelectOption
                    value="pvc-default"
                    label='Ephemeral PVC using cluster default StorageClass (storageClassName: "")'
                  />
                  <FormSelectOption value="pvc-named" label="Ephemeral PVC using a specific StorageClass" />
                </FormSelect>
                <FormHelperText>
                  <HelperText>
                    <HelperTextItem>
                      Omitting <code className="mirror-mono">storageClassName</code> uses node-local <code className="mirror-mono">emptyDir</code>; setting an explicit empty string <code className="mirror-mono">&quot;&quot;</code> provisions an ephemeral PVC with the cluster default StorageClass.
                    </HelperTextItem>
                  </HelperText>
                </FormHelperText>
              </FormGroup>

              {storageMode === 'pvc-named' && (
                <FormGroup label="StorageClass name" fieldId="worker-storage-class">
                  <TextInput
                    id="worker-storage-class"
                    aria-label="StorageClass name"
                    placeholder="e.g. gp3-csi"
                    value={storageClassName}
                    onChange={(_e, v) => setStorageClassName(v)}
                    validated={namedClassInvalid ? 'error' : 'default'}
                  />
                  {namedClassInvalid && (
                    <FormHelperText>
                      <HelperText>
                        <HelperTextItem variant="error">
                          Enter a StorageClass name, or select cluster default StorageClass.
                        </HelperTextItem>
                      </HelperText>
                    </FormHelperText>
                  )}
                </FormGroup>
              )}

              <FormGroup label="Buffer size (spec.workerStorage.size)" fieldId="worker-storage-size">
                <TextInput
                  id="worker-storage-size"
                  aria-label="Worker buffer size"
                  placeholder={`${defaults?.defaultWorkerStorageSize ?? '10Gi'} (default)`}
                  value={bufferSize}
                  onChange={(_e, v) => setBufferSize(v)}
                />
                <FormHelperText>
                  <HelperText>
                    <HelperTextItem>
                      Kubernetes resource quantity (e.g. <code className="mirror-mono">50Gi</code>, <code className="mirror-mono">100Gi</code>). Leave empty for the {defaults?.defaultWorkerStorageSize ?? '10Gi'} default.
                    </HelperTextItem>
                  </HelperText>
                </FormHelperText>
              </FormGroup>

              <FormGroup label="Max retries per image (spec.maxRetries)" fieldId="target-max-retries">
                <TextInput
                  id="target-max-retries"
                  aria-label="Max retries"
                  type="number"
                  placeholder={`${defaults?.defaultMaxRetries ?? 10} (default)`}
                  value={maxRetries}
                  onChange={(_e, v) => setMaxRetries(v)}
                  validated={retriesInvalid ? 'error' : 'default'}
                />
                <FormHelperText>
                  <HelperText>
                    <HelperTextItem variant={retriesInvalid ? 'error' : 'default'}>
                      {retriesInvalid
                        ? 'Must be an integer of at least 1, or empty to use the default.'
                        : `Failed attempts before an image is marked permanently failed (default: ${defaults?.defaultMaxRetries ?? 10}).`}
                    </HelperTextItem>
                  </HelperText>
                </FormHelperText>
              </FormGroup>

              <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 8 }}>
                <FlexItem>
                  <Button
                    variant="primary"
                    onClick={saveStorageAndRetries}
                    isDisabled={savingStorage || namedClassInvalid || retriesInvalid}
                    isLoading={savingStorage}
                  >
                    Save storage &amp; retries
                  </Button>
                </FlexItem>
                <FlexItem>
                  <Button variant="secondary" onClick={resetStorage} isDisabled={savingStorage}>
                    Reset
                  </Button>
                </FlexItem>
              </Flex>
            </Form>
          </CardBody>
        </Card>
      </FlexItem>

      <FlexItem>
        <PodConfigCard
          idPrefix="manager"
          title="Manager Pod (spec.manager)"
          description="Compute resources, node selector, and tolerations applied to the MirrorTarget manager Deployment."
          fieldKey="manager"
          namespace={namespace}
          targetName={targetName}
          initial={manager}
          onSaved={() => onSaved('manager')}
        />
      </FlexItem>

      <FlexItem>
        <PodConfigCard
          idPrefix="worker"
          title="Worker Pods (spec.worker)"
          description="Compute resources, node selector, and tolerations applied to ephemeral worker pods."
          fieldKey="worker"
          namespace={namespace}
          targetName={targetName}
          initial={worker}
          onSaved={() => onSaved('worker')}
        />
      </FlexItem>
    </Flex>
  );
};
