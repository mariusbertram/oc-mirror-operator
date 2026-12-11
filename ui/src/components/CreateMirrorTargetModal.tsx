import React, { useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  ExpandableSection,
  Flex,
  FlexItem,
  Form,
  FormGroup,
  FormHelperText,
  HelperText,
  HelperTextItem,
  Label,
  Switch,
  TextInput,
} from '@patternfly/react-core';
import { Link } from '@router';
import { ConfirmationModal } from '@compat';
import { createMirrorTarget, getApiUrl, listImageSets } from '../api/client';
import type { CreateMirrorTargetResponse, ImageSetInventoryRow } from '../api/types';
import {
  buildMirrorTargetYaml,
  isValidDnsLabel,
  isValidDnsSubdomain,
  nativeCreateYamlPath,
} from './yamlPreview';

interface CreateMirrorTargetModalProps {
  isOpen: boolean;
  defaultNamespace: string;
  onClose: () => void;
  onCreated: (created: CreateMirrorTargetResponse) => void;
}

export const CreateMirrorTargetModal: React.FC<CreateMirrorTargetModalProps> = ({
  isOpen,
  defaultNamespace,
  onClose,
  onCreated,
}) => {
  const [namespace, setNamespace] = useState(defaultNamespace);
  const [name, setName] = useState('');
  const [registry, setRegistry] = useState('');
  const [insecure, setInsecure] = useState(false);
  const [authSecret, setAuthSecret] = useState('');
  const [pollInterval, setPollInterval] = useState('');
  const [selectedImageSets, setSelectedImageSets] = useState<string[]>([]);
  const [inventory, setInventory] = useState<ImageSetInventoryRow[]>([]);
  const [showYaml, setShowYaml] = useState(true);
  const [copied, setCopied] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [touched, setTouched] = useState(false);

  useEffect(() => {
    if (!isOpen) return;
    setNamespace((prev) => prev || defaultNamespace);
    setSubmitError(null);
    setCopied(false);
    listImageSets()
      .then(setInventory)
      .catch(() => {
        // Non-fatal: users can still create a MirrorTarget without pre-attaching ImageSets.
      });
  }, [isOpen, defaultNamespace]);

  // Group same-namespace ImageSets and note which targets already reference them.
  const sameNamespaceImageSets = useMemo(() => {
    const ns = namespace.trim();
    const byName = new Map<string, Set<string>>();
    for (const row of inventory) {
      if (ns && row.namespace !== ns) continue;
      if (!byName.has(row.name)) {
        byName.set(row.name, new Set<string>());
      }
      if (row.targetName) {
        byName.get(row.name)?.add(row.targetName);
      }
    }
    return Array.from(byName.entries())
      .map(([isName, targets]) => ({
        name: isName,
        targets: Array.from(targets).sort(),
      }))
      .sort((a, b) => a.name.localeCompare(b.name));
  }, [inventory, namespace]);

  // Drop selected ImageSets that do not belong to the chosen namespace when namespace changes.
  useEffect(() => {
    const allowed = new Set(sameNamespaceImageSets.map((item) => item.name));
    setSelectedImageSets((prev) => prev.filter((item) => allowed.has(item)));
  }, [sameNamespaceImageSets]);

  const sharedSelected = useMemo(
    () =>
      sameNamespaceImageSets.filter(
        (item) => selectedImageSets.includes(item.name) && item.targets.length > 0,
      ),
    [sameNamespaceImageSets, selectedImageSets],
  );

  const payload = useMemo(
    () => ({
      namespace: namespace.trim(),
      name: name.trim(),
      registry: registry.trim(),
      insecure,
      authSecret: authSecret.trim() || undefined,
      pollInterval: pollInterval.trim() || undefined,
      imageSets: selectedImageSets.length > 0 ? selectedImageSets : undefined,
    }),
    [namespace, name, registry, insecure, authSecret, pollInterval, selectedImageSets],
  );

  const yamlPreview = useMemo(() => buildMirrorTargetYaml(payload), [payload]);

  const nsValid = isValidDnsLabel(payload.namespace);
  const nameValid = isValidDnsSubdomain(payload.name);
  const registryValid = payload.registry.length > 0;
  const formValid = nsValid && nameValid && registryValid;

  const consoleResourcesAvailable = Boolean(getApiUrl(''));
  const nativeYamlHref = nativeCreateYamlPath('MirrorTarget', payload.namespace);

  const resetAndClose = () => {
    if (submitting) return;
    setName('');
    setRegistry('');
    setInsecure(false);
    setAuthSecret('');
    setPollInterval('');
    setSelectedImageSets([]);
    setSubmitError(null);
    setTouched(false);
    onClose();
  };

  const toggleImageSet = (isName: string, checked: boolean) => {
    setSelectedImageSets((prev) =>
      checked ? Array.from(new Set([...prev, isName])) : prev.filter((item) => item !== isName),
    );
  };

  const handleCopyYaml = () => {
    navigator.clipboard?.writeText(yamlPreview).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    }).catch(() => {});
  };

  const handleSubmit = async () => {
    setTouched(true);
    setSubmitError(null);
    if (!formValid || submitting) return;
    setSubmitting(true);
    try {
      const created = await createMirrorTarget(payload);
      setName('');
      setRegistry('');
      setInsecure(false);
      setAuthSecret('');
      setPollInterval('');
      setSelectedImageSets([]);
      setTouched(false);
      onCreated(created);
    } catch (e: unknown) {
      setSubmitError(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <ConfirmationModal
      isOpen={isOpen}
      onClose={resetAndClose}
      title="Create Mirror Target"
      variant="large"
      footer={
        <Flex alignItems={{ default: 'alignItemsCenter' }} gap={{ default: 'gapSm' }} style={{ width: '100%' }}>
          <FlexItem>
            <Button
              variant="primary"
              onClick={handleSubmit}
              isLoading={submitting}
              isDisabled={submitting || (touched && !formValid)}
            >
              Create Mirror Target
            </Button>
          </FlexItem>
          <FlexItem>
            <Button variant="link" onClick={resetAndClose} isDisabled={submitting}>
              Cancel
            </Button>
          </FlexItem>
          {consoleResourcesAvailable && (
            <FlexItem align={{ default: 'alignRight' }}>
              <Link to={nativeYamlHref}>Open native YAML editor</Link>
            </FlexItem>
          )}
        </Flex>
      }
    >
      <Form>
        {submitError && (
          <Alert variant="danger" title="Could not create Mirror Target" isInline>
            {submitError}
          </Alert>
        )}

        <FormGroup label="Namespace" isRequired fieldId="create-mt-namespace">
          <TextInput
            id="create-mt-namespace"
            value={namespace}
            onChange={(_e, v) => setNamespace(v)}
            placeholder="oc-mirror-operator"
            validated={touched && !nsValid ? 'error' : 'default'}
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem variant={touched && !nsValid ? 'error' : 'default'}>
                {touched && !nsValid
                  ? 'Enter a valid lowercase DNS label namespace.'
                  : 'The MirrorTarget and any attached ImageSets must live in the same namespace.'}
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Name" isRequired fieldId="create-mt-name">
          <TextInput
            id="create-mt-name"
            value={name}
            onChange={(_e, v) => setName(v)}
            placeholder="production"
            validated={touched && !nameValid ? 'error' : 'default'}
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem variant={touched && !nameValid ? 'error' : 'default'}>
                {touched && !nameValid
                  ? 'Enter a valid lowercase DNS-1123 name (a-z, 0-9, -, .).'
                  : 'Kubernetes resource name for this MirrorTarget.'}
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Target registry" isRequired fieldId="create-mt-registry">
          <TextInput
            id="create-mt-registry"
            value={registry}
            onChange={(_e, v) => setRegistry(v)}
            placeholder="registry.example.com/oc-mirror"
            validated={touched && !registryValid ? 'error' : 'default'}
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem variant={touched && !registryValid ? 'error' : 'default'}>
                {touched && !registryValid
                  ? 'Target registry is required.'
                  : 'Destination registry host and optional repository prefix.'}
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Registry options" fieldId="create-mt-insecure">
          <Switch
            id="create-mt-insecure"
            label="Allow insecure registry (HTTP or self-signed TLS)"
            isChecked={insecure}
            onChange={(_e, checked) => setInsecure(checked)}
            isDisabled={submitting}
          />
        </FormGroup>

        <FormGroup label="Auth Secret (optional)" fieldId="create-mt-auth-secret">
          <TextInput
            id="create-mt-auth-secret"
            value={authSecret}
            onChange={(_e, v) => setAuthSecret(v)}
            placeholder="registry-credentials"
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem>
                Name of a Secret in the same namespace containing registry credentials.
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Poll interval (optional)" fieldId="create-mt-poll-interval">
          <TextInput
            id="create-mt-poll-interval"
            value={pollInterval}
            onChange={(_e, v) => setPollInterval(v)}
            placeholder="24h"
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem>
                Leave empty for the default (24h), set 0s to disable, or at least 10m.
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        {sameNamespaceImageSets.length > 0 && (
          <FormGroup label="Attach existing ImageSets (optional)" fieldId="create-mt-imagesets">
            <Flex direction={{ default: 'column' }} gap={{ default: 'gapXs' }}>
              {sameNamespaceImageSets.map((item) => (
                <FlexItem key={item.name}>
                  <Flex alignItems={{ default: 'alignItemsCenter' }} gap={{ default: 'gapSm' }}>
                    <FlexItem>
                      <Checkbox
                        id={`create-mt-is-${item.name}`}
                        label={item.name}
                        isChecked={selectedImageSets.includes(item.name)}
                        onChange={(_e, checked) => toggleImageSet(item.name, checked)}
                        isDisabled={submitting}
                      />
                    </FlexItem>
                    {item.targets.length > 0 && (
                      <FlexItem>
                        <Label isCompact color="blue">
                          Shared: {item.targets.join(', ')}
                        </Label>
                      </FlexItem>
                    )}
                  </Flex>
                </FlexItem>
              ))}
            </Flex>
            {sharedSelected.length > 0 && (
              <Alert
                variant="info"
                isInline
                title="Shared ImageSet selection"
                style={{ marginTop: 8 }}
              >
                {sharedSelected.map((item) => `"${item.name}" (${item.targets.join(', ')})`).join('; ')}{' '}
                {sharedSelected.length === 1 ? 'is' : 'are'} already referenced by another MirrorTarget.
                This target will mirror {sharedSelected.length === 1 ? 'it' : 'them'} independently without modifying other targets.
              </Alert>
            )}
          </FormGroup>
        )}

        <ExpandableSection
          toggleText={showYaml ? 'Hide YAML preview' : 'Review YAML preview'}
          onToggle={(_e, expanded) => setShowYaml(expanded)}
          isExpanded={showYaml}
        >
          <Flex justifyContent={{ default: 'justifyContentSpaceBetween' }} alignItems={{ default: 'alignItemsCenter' }} style={{ marginBottom: 6 }}>
            <FlexItem>
              <span className="mirror-sub-text">Review the manifest that will be created (GitOps / admission preview).</span>
            </FlexItem>
            <FlexItem>
              <Button variant="secondary" size="sm" onClick={handleCopyYaml}>
                {copied ? 'Copied' : 'Copy YAML'}
              </Button>
            </FlexItem>
          </Flex>
          <pre className="mirror-yaml mirror-resource-preview">{yamlPreview}</pre>
        </ExpandableSection>
      </Form>
    </ConfirmationModal>
  );
};
