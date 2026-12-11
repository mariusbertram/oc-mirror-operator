import React, { useMemo, useState } from 'react';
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
  HelperText,
  HelperTextItem,
  Switch,
  Tab,
  Tabs,
  TabTitleText,
  TextInput,
} from '@patternfly/react-core';
import { CopyIcon } from '@patternfly/react-icons';
import type { MirrorExportSpec } from '../../api/types';
import { MirrorContentEditor } from '../../components/MirrorContentEditor';
import { cleanMirrorExportSpec, mirrorExportToYaml } from './yaml';

export interface MirrorExportEditorProps {
  mode: 'create' | 'edit';
  initialName?: string;
  namespace?: string;
  initialSpec: MirrorExportSpec;
  /** metadata.generation that initialSpec was read at. */
  initialGeneration?: number;
  saving?: boolean;
  error?: string | null;
  onSubmit: (payload: { name: string; spec: MirrorExportSpec; baseGeneration?: number }) => Promise<void> | void;
  onCancel?: () => void;
}

const DNS_SUBDOMAIN_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;

export const MirrorExportEditor: React.FC<MirrorExportEditorProps> = ({
  mode,
  initialName = '',
  namespace,
  initialSpec,
  initialGeneration,
  saving = false,
  error = null,
  onSubmit,
  onCancel,
}) => {
  const [name, setName] = useState(initialName);
  const [spec, setSpec] = useState<MirrorExportSpec>(initialSpec);
  // Background polling updates the props; keep the generation the edit started from
  // so a concurrent spec change is reported instead of silently overwritten.
  const [baseGeneration] = useState(initialGeneration);
  const [editorTab, setEditorTab] = useState<string | number>('endpoints');
  const [copiedYaml, setCopiedYaml] = useState(false);

  const trimmedName = name.trim();
  const nameInvalid = mode === 'create' && trimmedName !== '' && (!DNS_SUBDOMAIN_RE.test(trimmedName) || trimmedName.length > 253);
  const destRegistryEmpty = spec.destination.registry.trim() === '';
  const caKeyWithoutName = Boolean(
    spec.source?.caBundle?.key?.trim() && !spec.source?.caBundle?.configMapName?.trim(),
  );
  const canSubmit = !saving && !destRegistryEmpty && !caKeyWithoutName && (mode === 'edit' || (trimmedName !== '' && !nameInvalid));

  const yamlPreview = useMemo(
    () => mirrorExportToYaml(mode === 'create' ? name : initialName, namespace, spec),
    [mode, name, initialName, namespace, spec],
  );

  const updateSource = (patch: Partial<NonNullable<MirrorExportSpec['source']>>) => {
    setSpec((prev) => ({
      ...prev,
      source: {
        ...(prev.source ?? {}),
        ...patch,
      },
    }));
  };

  const updateCABundle = (field: 'configMapName' | 'key', value: string) => {
    setSpec((prev) => {
      const current = prev.source?.caBundle ?? { configMapName: '' };
      const nextCA = { ...current, [field]: value };
      const cleared = !nextCA.configMapName.trim() && !(nextCA.key ?? '').trim();
      return {
        ...prev,
        source: {
          ...(prev.source ?? {}),
          caBundle: cleared ? undefined : nextCA,
        },
      };
    });
  };

  const handleCopyYaml = async () => {
    try {
      await navigator.clipboard.writeText(yamlPreview);
      setCopiedYaml(true);
      setTimeout(() => setCopiedYaml(false), 2000);
    } catch {
      /* clipboard unavailable */
    }
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!canSubmit) return;
    await onSubmit({
      name: mode === 'create' ? trimmedName : initialName,
      spec: cleanMirrorExportSpec(spec),
      baseGeneration,
    });
  };

  return (
    <Form onSubmit={handleSubmit}>
      {error && (
        <Alert variant="danger" title={mode === 'create' ? 'Failed to create MirrorExport' : 'Failed to save MirrorExport'} isInline>
          {error}
        </Alert>
      )}

      <Tabs
        activeKey={editorTab}
        onSelect={(_e, k) => setEditorTab(k)}
        style={{ marginBottom: 16 }}
      >
        <Tab eventKey="endpoints" title={<TabTitleText>Destination &amp; Source</TabTitleText>} />
        <Tab eventKey="mirror" title={<TabTitleText>Mirror Content</TabTitleText>} />
        <Tab eventKey="yaml" title={<TabTitleText>YAML Preview</TabTitleText>} />
      </Tabs>

      {editorTab === 'endpoints' && (
        <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
          {mode === 'create' && (
            <FlexItem>
              <Card>
                <CardTitle>Metadata</CardTitle>
                <CardBody>
                  <FormGroup label="MirrorExport name" isRequired fieldId="export-name">
                    <TextInput
                      id="export-name"
                      aria-label="MirrorExport name"
                      placeholder="e.g. ocp-4-18-airgap"
                      isRequired
                      value={name}
                      isDisabled={saving}
                      validated={nameInvalid ? 'error' : 'default'}
                      onChange={(_e, v) => setName(v)}
                    />
                    <FormHelperText>
                      <HelperText>
                        <HelperTextItem variant={nameInvalid ? 'error' : 'default'}>
                          {nameInvalid
                            ? 'Must be a valid DNS-1123 subdomain (lowercase letters, digits, "-" or ".").'
                            : namespace
                              ? `Created in namespace "${namespace}".`
                              : 'Created in the operator namespace.'}
                        </HelperTextItem>
                      </HelperText>
                    </FormHelperText>
                  </FormGroup>
                </CardBody>
              </Card>
            </FlexItem>
          )}

          <FlexItem>
            <Card>
              <CardTitle>Destination registry</CardTitle>
              <CardBody>
                <FormGroup label="Destination registry" isRequired fieldId="export-dest-registry">
                  <TextInput
                    id="export-dest-registry"
                    aria-label="Destination registry"
                    placeholder="e.g. registry.airgap.example.com/mirror"
                    isRequired
                    value={spec.destination.registry}
                    isDisabled={saving}
                    onChange={(_e, v) =>
                      setSpec((prev) => ({
                        ...prev,
                        destination: { ...prev.destination, registry: v },
                      }))
                    }
                  />
                  <FormHelperText>
                    <HelperText>
                      <HelperTextItem>
                        Used only to compute destination image references and generated IDMS/ITMS/Catalog manifests.
                        This cluster does not need network access to the destination registry and never copies images to it.
                      </HelperTextItem>
                    </HelperText>
                  </FormHelperText>
                </FormGroup>

                <FormGroup fieldId="export-dest-insecure" style={{ marginTop: 12 }}>
                  <Switch
                    id="export-dest-insecure"
                    label="Mark destination registry as insecure (non-TLS / self-signed) in generated manifests"
                    isChecked={Boolean(spec.destination.insecure)}
                    isDisabled={saving}
                    onChange={(_e, checked) =>
                      setSpec((prev) => ({
                        ...prev,
                        destination: { ...prev.destination, insecure: checked },
                      }))
                    }
                  />
                </FormGroup>
              </CardBody>
            </Card>
          </FlexItem>

          <FlexItem>
            <Card>
              <CardTitle>Source override (optional)</CardTitle>
              <CardBody>
                <p style={{ marginBottom: 12 }}>
                  Omit to resolve directly against upstream registries and the public Cincinnati graph API, or
                  configure a local source registry, credentials Secret reference, and custom CA bundle ConfigMap reference.
                </p>

                <FormGroup label="Source registry" fieldId="export-source-registry">
                  <TextInput
                    id="export-source-registry"
                    aria-label="Source registry"
                    placeholder="e.g. registry.local:5000 (optional)"
                    value={spec.source?.registry ?? ''}
                    isDisabled={saving}
                    onChange={(_e, v) => updateSource({ registry: v })}
                  />
                </FormGroup>

                <FormGroup fieldId="export-source-insecure" style={{ marginTop: 12 }}>
                  <Switch
                    id="export-source-insecure"
                    label="Allow insecure (non-TLS / self-signed) connections to the source registry"
                    isChecked={Boolean(spec.source?.insecure)}
                    isDisabled={saving}
                    onChange={(_e, checked) => updateSource({ insecure: checked })}
                  />
                </FormGroup>

                <FormGroup label="Credentials Secret reference (authSecret)" fieldId="export-source-authsecret" style={{ marginTop: 12 }}>
                  <TextInput
                    id="export-source-authsecret"
                    aria-label="Source credentials Secret name"
                    placeholder="Secret name in the same namespace (optional)"
                    value={spec.source?.authSecret ?? ''}
                    isDisabled={saving}
                    onChange={(_e, v) => updateSource({ authSecret: v })}
                  />
                  <FormHelperText>
                    <HelperText>
                      <HelperTextItem>
                        Name of a Secret containing <code className="mirror-mono">.dockerconfigjson</code> mounted read-only into the export build Job.
                        Secret contents are never fetched or revealed by the console.
                      </HelperTextItem>
                    </HelperText>
                  </FormHelperText>
                </FormGroup>

                <Flex gap={{ default: 'gapMd' }} flexWrap={{ default: 'wrap' }} style={{ marginTop: 12 }}>
                  <FlexItem grow={{ default: 'grow' }}>
                    <FormGroup label="CA bundle ConfigMap reference" fieldId="export-source-ca-cm">
                      <TextInput
                        id="export-source-ca-cm"
                        aria-label="CA bundle ConfigMap name"
                        placeholder="ConfigMap name in the same namespace (optional)"
                        value={spec.source?.caBundle?.configMapName ?? ''}
                        isDisabled={saving}
                        validated={caKeyWithoutName ? 'error' : 'default'}
                        onChange={(_e, v) => updateCABundle('configMapName', v)}
                      />
                      {caKeyWithoutName && (
                        <FormHelperText>
                          <HelperText>
                            <HelperTextItem variant="error">
                              ConfigMap name is required when a CA bundle key is specified.
                            </HelperTextItem>
                          </HelperText>
                        </FormHelperText>
                      )}
                    </FormGroup>
                  </FlexItem>
                  <FlexItem style={{ minWidth: 240 }}>
                    <FormGroup label="CA bundle key" fieldId="export-source-ca-key">
                      <TextInput
                        id="export-source-ca-key"
                        aria-label="CA bundle ConfigMap key"
                        placeholder="ca-bundle.crt (default)"
                        value={spec.source?.caBundle?.key ?? ''}
                        isDisabled={saving}
                        onChange={(_e, v) => updateCABundle('key', v)}
                      />
                    </FormGroup>
                  </FlexItem>
                </Flex>
              </CardBody>
            </Card>
          </FlexItem>
        </Flex>
      )}

      {editorTab === 'mirror' && (
        <Card>
          <CardBody>
            <MirrorContentEditor
              value={spec.mirror}
              onChange={(mirror) => setSpec((prev) => ({ ...prev, mirror }))}
              disabled={saving}
            />
          </CardBody>
        </Card>
      )}

      {editorTab === 'yaml' && (
        <Card>
          <CardTitle>
            <Flex alignItems={{ default: 'alignItemsCenter' }}>
              <FlexItem grow={{ default: 'grow' }}>MirrorExport YAML preview</FlexItem>
              <FlexItem>
                <Button variant="secondary" size="sm" onClick={handleCopyYaml}>
                  <CopyIcon /> {copiedYaml ? 'Copied' : 'Copy YAML'}
                </Button>
              </FlexItem>
            </Flex>
          </CardTitle>
          <CardBody>
            <p style={{ marginBottom: 12 }}>
              Review the generated <code className="mirror-mono">MirrorExport</code> manifest before saving.
              Credentials and CA bundles are stored by reference name only.
            </p>
            <pre className="mirror-yaml">{yamlPreview}</pre>
          </CardBody>
        </Card>
      )}

      <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 16 }}>
        <FlexItem>
          <Button type="submit" variant="primary" isDisabled={!canSubmit} isLoading={saving}>
            {mode === 'create' ? 'Create MirrorExport' : 'Save changes'}
          </Button>
        </FlexItem>
        {onCancel && (
          <FlexItem>
            <Button variant="link" onClick={onCancel} isDisabled={saving}>
              Cancel
            </Button>
          </FlexItem>
        )}
      </Flex>
    </Form>
  );
};
