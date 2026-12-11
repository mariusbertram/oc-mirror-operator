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
  Switch,
  TextArea,
  TextInput,
} from '@patternfly/react-core';
import { Link } from '@router';
import { ConfirmationModal } from '@compat';
import { createImageSet, getApiUrl } from '../api/client';
import type { CreateImageSetResponse } from '../api/types';
import {
  buildImageSetYaml,
  isValidDnsLabel,
  isValidDnsSubdomain,
  nativeCreateYamlPath,
} from './yamlPreview';

const KNOWN_ARCHITECTURES = ['amd64', 'arm64', 'ppc64le', 's390x'] as const;

interface CreateImageSetModalProps {
  isOpen: boolean;
  defaultNamespace: string;
  onClose: () => void;
  onCreated: (created: CreateImageSetResponse) => void;
}

export const CreateImageSetModal: React.FC<CreateImageSetModalProps> = ({
  isOpen,
  defaultNamespace,
  onClose,
  onCreated,
}) => {
  const [namespace, setNamespace] = useState(defaultNamespace);
  const [name, setName] = useState('');
  const [additionalImagesText, setAdditionalImagesText] = useState('');
  const [architectures, setArchitectures] = useState<string[]>([]);
  const [requireSignedImages, setRequireSignedImages] = useState(false);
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
  }, [isOpen, defaultNamespace]);

  const additionalImages = useMemo(
    () =>
      additionalImagesText
        .split('\n')
        .map((line) => line.trim())
        .filter(Boolean)
        .map((imgName) => ({ name: imgName })),
    [additionalImagesText],
  );

  const payload = useMemo(
    () => ({
      namespace: namespace.trim(),
      name: name.trim(),
      additionalImages: additionalImages.length > 0 ? additionalImages : undefined,
      architectures: architectures.length > 0 ? architectures : undefined,
      requireSignedImages: requireSignedImages || undefined,
    }),
    [namespace, name, additionalImages, architectures, requireSignedImages],
  );

  const yamlPreview = useMemo(() => buildImageSetYaml(payload), [payload]);

  const nsValid = isValidDnsLabel(payload.namespace);
  const nameValid = isValidDnsSubdomain(payload.name);
  const formValid = nsValid && nameValid;

  const consoleResourcesAvailable = Boolean(getApiUrl(''));
  const nativeYamlHref = nativeCreateYamlPath('ImageSet', payload.namespace);

  const resetAndClose = () => {
    if (submitting) return;
    setName('');
    setAdditionalImagesText('');
    setArchitectures([]);
    setRequireSignedImages(false);
    setSubmitError(null);
    setTouched(false);
    onClose();
  };

  const toggleArchitecture = (arch: string, checked: boolean) => {
    setArchitectures((prev) =>
      checked ? Array.from(new Set([...prev, arch])) : prev.filter((item) => item !== arch),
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
      const created = await createImageSet(payload);
      setName('');
      setAdditionalImagesText('');
      setArchitectures([]);
      setRequireSignedImages(false);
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
      title="Create ImageSet"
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
              Create ImageSet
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
          <Alert variant="danger" title="Could not create ImageSet" isInline>
            {submitError}
          </Alert>
        )}

        <FormGroup label="Namespace" isRequired fieldId="create-is-namespace">
          <TextInput
            id="create-is-namespace"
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
                  : 'Create the ImageSet in the same namespace as the MirrorTarget(s) that will attach it.'}
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Name" isRequired fieldId="create-is-name">
          <TextInput
            id="create-is-name"
            value={name}
            onChange={(_e, v) => setName(v)}
            placeholder="platform-4-18"
            validated={touched && !nameValid ? 'error' : 'default'}
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem variant={touched && !nameValid ? 'error' : 'default'}>
                {touched && !nameValid
                  ? 'Enter a valid lowercase DNS-1123 name (a-z, 0-9, -, .).'
                  : 'Releases, operator catalogs, and Helm charts can be added after creation or via native YAML.'}
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Additional images (optional)" fieldId="create-is-additional-images">
          <TextArea
            id="create-is-additional-images"
            value={additionalImagesText}
            onChange={(_e, v) => setAdditionalImagesText(v)}
            placeholder={'registry.redhat.io/ubi9/ubi:latest\nquay.io/example/app:v1.0.0'}
            rows={4}
            isDisabled={submitting}
          />
          <FormHelperText>
            <HelperText>
              <HelperTextItem>
                One container image reference per line. Leave empty to start with an empty ImageSet.
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Architectures (optional)" fieldId="create-is-architectures">
          <Flex gap={{ default: 'gapMd' }}>
            {KNOWN_ARCHITECTURES.map((arch) => (
              <FlexItem key={arch}>
                <Checkbox
                  id={`create-is-arch-${arch}`}
                  label={arch}
                  isChecked={architectures.includes(arch)}
                  onChange={(_e, checked) => toggleArchitecture(arch, checked)}
                  isDisabled={submitting}
                />
              </FlexItem>
            ))}
          </Flex>
          <FormHelperText>
            <HelperText>
              <HelperTextItem>
                Leave all unchecked to mirror all architectures published by upstream images.
              </HelperTextItem>
            </HelperText>
          </FormHelperText>
        </FormGroup>

        <FormGroup label="Signature policy" fieldId="create-is-signed">
          <Switch
            id="create-is-signed"
            label="Require signed images"
            isChecked={requireSignedImages}
            onChange={(_e, checked) => setRequireSignedImages(checked)}
            isDisabled={submitting}
          />
        </FormGroup>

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
