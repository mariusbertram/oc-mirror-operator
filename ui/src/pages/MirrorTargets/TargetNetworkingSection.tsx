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
  TextInput,
  Title,
} from '@patternfly/react-core';
import { patchMirrorTargetSpec } from '../../api/client';
import type { MirrorTargetSpecWire } from '../../api/types';

function redactProxyForPreview(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  try {
    const parsed = new URL(trimmed);
    if (parsed.username || parsed.password) {
      parsed.password = parsed.password ? 'xxxxx' : '';
      return parsed.toString().replace(/\/$/, '');
    }
    return trimmed;
  } catch {
    const at = trimmed.indexOf('@');
    if (at > 0) {
      const prefix = trimmed.slice(0, at);
      const colon = prefix.indexOf(':');
      if (colon >= 0) return `${prefix.slice(0, colon)}:xxxxx${trimmed.slice(at)}`;
      return `xxxxx${trimmed.slice(at)}`;
    }
    return trimmed;
  }
}

interface TargetNetworkingSectionProps {
  namespace: string;
  targetName: string;
  expose?: MirrorTargetSpecWire['expose'];
  proxy?: MirrorTargetSpecWire['proxy'];
  caBundle?: MirrorTargetSpecWire['caBundle'];
  defaults?: MirrorTargetSpecWire['defaults'];
  onSaved: () => void;
}

export const TargetNetworkingSection: React.FC<TargetNetworkingSectionProps> = ({
  namespace,
  targetName,
  expose,
  proxy,
  caBundle,
  defaults,
  onSaved,
}) => {
  const isLegacyGatewayAPI = expose?.type === 'GatewayAPI';

  const [exposeType, setExposeType] = useState<string>(isLegacyGatewayAPI ? '' : (expose?.type ?? ''));
  const [exposeHost, setExposeHost] = useState<string>(expose?.host ?? '');
  const [ingressClassName, setIngressClassName] = useState<string>(expose?.ingressClassName ?? '');
  const [exposeTouched, setExposeTouched] = useState(false);

  const [httpProxy, setHttpProxy] = useState<string>(proxy?.httpProxy ?? '');
  const [httpsProxy, setHttpsProxy] = useState<string>(proxy?.httpsProxy ?? '');
  const [noProxy, setNoProxy] = useState<string>(proxy?.noProxy ?? '');

  const [caConfigMapName, setCaConfigMapName] = useState<string>(caBundle?.configMapName ?? '');
  const [caKey, setCaKey] = useState<string>(caBundle?.key ?? '');

  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  const syncFromProps = () => {
    const legacyGW = expose?.type === 'GatewayAPI';
    setExposeType(legacyGW ? '' : (expose?.type ?? ''));
    setExposeHost(expose?.host ?? '');
    setIngressClassName(expose?.ingressClassName ?? '');
    setExposeTouched(false);
    setHttpProxy(proxy?.httpProxy ?? '');
    setHttpsProxy(proxy?.httpsProxy ?? '');
    setNoProxy(proxy?.noProxy ?? '');
    setCaConfigMapName(caBundle?.configMapName ?? '');
    setCaKey(caBundle?.key ?? '');
  };

  const resetForm = () => {
    syncFromProps();
    setError(null);
    setSuccess(null);
  };

  useEffect(() => {
    syncFromProps();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [expose, proxy, caBundle]);

  const routeAvailable = defaults?.routeAvailable ?? false;
  const ingressAvailable = defaults?.ingressAvailable ?? true;
  const autoEffective = routeAvailable ? 'Route' : 'Service';
  const effectiveNoProxy = [
    defaults?.noProxyClusterDefaults ?? 'localhost,127.0.0.1,.svc,.svc.cluster.local',
    noProxy.trim(),
  ]
    .filter(Boolean)
    .join(',');

  const caInvalid = !caConfigMapName.trim() && caKey.trim() !== '';

  const save = async () => {
    setSaving(true);
    setError(null);
    setSuccess(null);
    try {
      const patchBody: Parameters<typeof patchMirrorTargetSpec>[2] = {};

      // Only send expose if it wasn't an untouched YAML-only GatewayAPI config
      if (!isLegacyGatewayAPI || exposeTouched) {
        if (exposeType === '' && !exposeHost.trim() && !ingressClassName.trim()) {
          patchBody.expose = null;
        } else {
          patchBody.expose = {
            type: exposeType,
            ...(exposeType !== 'Service' && exposeHost.trim() ? { host: exposeHost.trim() } : {}),
            ...(exposeType === 'Ingress' && ingressClassName.trim()
              ? { ingressClassName: ingressClassName.trim() }
              : {}),
          };
        }
      }

      if (!httpProxy.trim() && !httpsProxy.trim() && !noProxy.trim()) {
        patchBody.proxy = null;
      } else {
        patchBody.proxy = {
          ...(httpProxy.trim() ? { httpProxy: httpProxy.trim() } : {}),
          ...(httpsProxy.trim() ? { httpsProxy: httpsProxy.trim() } : {}),
          ...(noProxy.trim() ? { noProxy: noProxy.trim() } : {}),
        };
      }

      if (!caConfigMapName.trim()) {
        patchBody.caBundle = null;
      } else {
        patchBody.caBundle = {
          configMapName: caConfigMapName.trim(),
          ...(caKey.trim() ? { key: caKey.trim() } : {}),
        };
      }

      await patchMirrorTargetSpec(namespace, targetName, patchBody);
      setSuccess('Networking and CA settings saved.');
      onSaved();
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Card>
      <CardTitle>Networking &amp; CA Bundle</CardTitle>
      <CardBody>
        {error && (
          <Alert variant="danger" title="Failed to save networking settings" isInline style={{ marginBottom: 16 }}>
            {error}
          </Alert>
        )}
        {success && (
          <Alert variant="success" title={success} isInline style={{ marginBottom: 16 }} />
        )}

        <Form onSubmit={(e) => e.preventDefault()}>
          <Title headingLevel="h3" size="md">Resource server exposure (spec.expose)</Title>

          <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
            <FlexItem>
              <span>Persisted mode: </span>
              <Label isCompact color={expose?.type ? 'blue' : 'grey'}>
                {expose?.type ? expose.type : 'Automatic (unset)'}
              </Label>
            </FlexItem>
            <FlexItem>
              <span>Effective mode: </span>
              <Label isCompact color="green">
                {defaults?.effectiveExposeType ?? autoEffective}
              </Label>
            </FlexItem>
          </Flex>

          {isLegacyGatewayAPI && !exposeTouched && (
            <Alert
              variant="warning"
              title="GatewayAPI exposure is configured in YAML but not implemented"
              isInline
            >
              {defaults?.gatewayAPIReason ?? 'GatewayAPI HTTPRoute creation is not implemented.'}{' '}
              {expose?.gatewayRef?.name && (
                <>
                  Current gatewayRef: <code className="mirror-mono">
                    {expose.gatewayRef.namespace ? `${expose.gatewayRef.namespace}/` : ''}
                    {expose.gatewayRef.name}
                  </code>.{' '}
                </>
              )}
              Leave this selector unchanged to preserve the YAML field, or choose a supported exposure mode below.
            </Alert>
          )}

          <FormGroup label="Exposure mode" fieldId="target-expose-type">
            <FormSelect
              id="target-expose-type"
              aria-label="Exposure mode"
              value={exposeType}
              onChange={(_e, v) => {
                setExposeType(v);
                setExposeTouched(true);
              }}
            >
              <FormSelectOption
                value=""
                label={`Automatic (defaults to ${autoEffective} on this cluster)`}
              />
              <FormSelectOption
                value="Route"
                label={`OpenShift Route${routeAvailable ? '' : ' (Route API not detected)'}`}
              />
              <FormSelectOption
                value="Ingress"
                label={`Kubernetes Ingress${ingressAvailable ? '' : ' (Ingress API not detected)'}`}
              />
              <FormSelectOption value="Service" label="ClusterIP Service only" />
              <FormSelectOption
                value="GatewayAPI"
                label="GatewayAPI (unavailable — HTTPRoute creation not implemented)"
                isDisabled
              />
            </FormSelect>
            <FormHelperText>
              <HelperText>
                <HelperTextItem>
                  Automatic selects OpenShift Route when the Route API is present, otherwise ClusterIP Service only.
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </FormGroup>

          {exposeType !== 'Service' && (
            <FormGroup label="External host" fieldId="target-expose-host">
              <TextInput
                id="target-expose-host"
                aria-label="External host"
                placeholder={exposeType === 'Ingress' ? 'mirror.example.com' : '(auto-generated for OpenShift Route)'}
                value={exposeHost}
                onChange={(_e, v) => {
                  setExposeHost(v);
                  setExposeTouched(true);
                }}
              />
              <FormHelperText>
                <HelperText>
                  <HelperTextItem>
                    {exposeType === 'Ingress'
                      ? 'Hostname for the Ingress rule.'
                      : 'Optional custom hostname for the OpenShift Route. Leave empty to auto-generate.'}
                  </HelperTextItem>
                </HelperText>
              </FormHelperText>
            </FormGroup>
          )}

          {exposeType === 'Ingress' && (
            <FormGroup label="IngressClass name" fieldId="target-ingress-class">
              <TextInput
                id="target-ingress-class"
                aria-label="IngressClass name"
                placeholder="(cluster default IngressClass)"
                value={ingressClassName}
                onChange={(_e, v) => {
                  setIngressClassName(v);
                  setExposeTouched(true);
                }}
              />
            </FormGroup>
          )}

          <Title headingLevel="h3" size="md" style={{ marginTop: 12 }}>Proxy configuration (spec.proxy)</Title>

          <FormGroup label="HTTP proxy" fieldId="target-http-proxy">
            <TextInput
              id="target-http-proxy"
              aria-label="HTTP proxy"
              placeholder="http://proxy.example.com:8080"
              value={httpProxy}
              onChange={(_e, v) => setHttpProxy(v)}
            />
            {proxy?.httpProxyHasCredentials && (
              <FormHelperText>
                <HelperText>
                  <HelperTextItem>
                    Stored credentials are redacted. Keep the <code className="mirror-mono">xxxxx</code> placeholder to preserve the stored password (even when changing host or port), or replace it with a new password.
                  </HelperTextItem>
                </HelperText>
              </FormHelperText>
            )}
          </FormGroup>

          <FormGroup label="HTTPS proxy" fieldId="target-https-proxy">
            <TextInput
              id="target-https-proxy"
              aria-label="HTTPS proxy"
              placeholder="https://proxy.example.com:8443"
              value={httpsProxy}
              onChange={(_e, v) => setHttpsProxy(v)}
            />
            {proxy?.httpsProxyHasCredentials && (
              <FormHelperText>
                <HelperText>
                  <HelperTextItem>
                    Stored credentials are redacted. Keep the <code className="mirror-mono">xxxxx</code> placeholder to preserve the stored password (even when changing host or port), or replace it with a new password.
                  </HelperTextItem>
                </HelperText>
              </FormHelperText>
            )}
          </FormGroup>

          <FormGroup label="Additional NO_PROXY entries" fieldId="target-no-proxy">
            <TextInput
              id="target-no-proxy"
              aria-label="Additional NO_PROXY entries"
              placeholder="10.0.0.0/8,172.30.0.0/16,.corp.local"
              value={noProxy}
              onChange={(_e, v) => setNoProxy(v)}
            />
            <FormHelperText>
              <HelperText>
                <HelperTextItem>
                  Effective NO_PROXY: <code className="mirror-mono">{effectiveNoProxy}</code>
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </FormGroup>

          {(httpProxy.trim() || httpsProxy.trim()) && (
            <Alert variant="info" title="Redacted proxy preview" isInline>
              {httpProxy.trim() && (
                <div>
                  HTTP_PROXY: <code className="mirror-mono">{redactProxyForPreview(httpProxy)}</code>
                </div>
              )}
              {httpsProxy.trim() && (
                <div>
                  HTTPS_PROXY: <code className="mirror-mono">{redactProxyForPreview(httpsProxy)}</code>
                </div>
              )}
            </Alert>
          )}

          <Title headingLevel="h3" size="md" style={{ marginTop: 12 }}>Custom CA bundle (spec.caBundle)</Title>

          <FormGroup label="ConfigMap name" fieldId="target-ca-cm">
            <TextInput
              id="target-ca-cm"
              aria-label="CA bundle ConfigMap name"
              placeholder="(none)"
              value={caConfigMapName}
              onChange={(_e, v) => setCaConfigMapName(v)}
              validated={caInvalid ? 'error' : 'default'}
            />
            <FormHelperText>
              <HelperText>
                <HelperTextItem variant={caInvalid ? 'error' : 'default'}>
                  {caInvalid
                    ? 'ConfigMap name is required when a CA bundle key is specified.'
                    : 'ConfigMap in this namespace containing a PEM-encoded CA bundle. Only the name and key are stored; contents are never read or displayed.'}
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </FormGroup>

          <FormGroup label="ConfigMap key" fieldId="target-ca-key">
            <TextInput
              id="target-ca-key"
              aria-label="CA bundle ConfigMap key"
              placeholder={`${defaults?.defaultCABundleKey ?? 'ca-bundle.crt'} (default)`}
              value={caKey}
              onChange={(_e, v) => setCaKey(v)}
            />
          </FormGroup>

          <Flex gap={{ default: 'gapSm' }} style={{ marginTop: 8 }}>
            <FlexItem>
              <Button
                variant="primary"
                onClick={save}
                isDisabled={saving || caInvalid}
                isLoading={saving}
              >
                Save networking &amp; CA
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
