import type { CreateImageSetPayload, CreateMirrorTargetPayload } from '../api/types';

function yamlString(value: string): string {
  if (/^[A-Za-z0-9_./:@-]+$/.test(value) && !/^(true|false|null|~|yes|no|on|off)$/i.test(value)) {
    return value;
  }
  return JSON.stringify(value);
}

export function buildMirrorTargetYaml(payload: CreateMirrorTargetPayload): string {
  const lines: string[] = [
    'apiVersion: mirror.openshift.io/v1alpha1',
    'kind: MirrorTarget',
    'metadata:',
    `  name: ${yamlString(payload.name.trim() || '<name>')}`,
    `  namespace: ${yamlString(payload.namespace.trim() || '<namespace>')}`,
    'spec:',
    `  registry: ${yamlString(payload.registry.trim() || '<registry>')}`,
  ];
  if (payload.insecure) {
    lines.push('  insecure: true');
  }
  if (payload.authSecret?.trim()) {
    lines.push(`  authSecret: ${yamlString(payload.authSecret.trim())}`);
  }
  if (payload.pollInterval?.trim()) {
    lines.push(`  pollInterval: ${yamlString(payload.pollInterval.trim())}`);
  }
  if (payload.checkExistInterval?.trim()) {
    lines.push(`  checkExistInterval: ${yamlString(payload.checkExistInterval.trim())}`);
  }
  if (payload.concurrency && payload.concurrency > 0) {
    lines.push(`  concurrency: ${payload.concurrency}`);
  }
  if (payload.batchSize && payload.batchSize > 0) {
    lines.push(`  batchSize: ${payload.batchSize}`);
  }
  const refs = (payload.imageSets ?? []).map((s) => s.trim()).filter(Boolean);
  if (refs.length > 0) {
    lines.push('  imageSets:');
    for (const ref of refs) {
      lines.push(`    - ${yamlString(ref)}`);
    }
  }
  return lines.join('\n') + '\n';
}

export function buildImageSetYaml(payload: CreateImageSetPayload): string {
  const lines: string[] = [
    'apiVersion: mirror.openshift.io/v1alpha1',
    'kind: ImageSet',
    'metadata:',
    `  name: ${yamlString(payload.name.trim() || '<name>')}`,
    `  namespace: ${yamlString(payload.namespace.trim() || '<namespace>')}`,
    'spec:',
  ];

  const archs = (payload.architectures ?? []).map((a) => a.trim()).filter(Boolean);
  const imgs = (payload.additionalImages ?? []).filter((i) => i.name.trim());
  const hasMirrorContent = archs.length > 0 || imgs.length > 0 || Boolean(payload.requireSignedImages);

  if (!hasMirrorContent) {
    lines.push('  mirror: {}');
    return lines.join('\n') + '\n';
  }

  lines.push('  mirror:');
  if (archs.length > 0) {
    lines.push('    architectures:');
    for (const arch of archs) {
      lines.push(`      - ${yamlString(arch)}`);
    }
  }
  if (payload.requireSignedImages) {
    lines.push('    requireSignedImages: true');
  }
  if (imgs.length > 0) {
    lines.push('    additionalImages:');
    for (const img of imgs) {
      lines.push(`      - name: ${yamlString(img.name.trim())}`);
      if (img.targetRepo?.trim()) {
        lines.push(`        targetRepo: ${yamlString(img.targetRepo.trim())}`);
      }
      if (img.targetTag?.trim()) {
        lines.push(`        targetTag: ${yamlString(img.targetTag.trim())}`);
      }
    }
  }
  return lines.join('\n') + '\n';
}

export function nativeCreateYamlPath(kind: 'MirrorTarget' | 'ImageSet', namespace: string): string {
  const ns = namespace.trim();
  const groupVersionKind = `mirror.openshift.io~v1alpha1~${kind}`;
  return ns
    ? `/k8s/ns/${encodeURIComponent(ns)}/${groupVersionKind}/~new`
    : `/k8s/all-namespaces/${groupVersionKind}/~new`;
}

const DNS_LABEL_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;
const DNS_SUBDOMAIN_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;

export function isValidDnsLabel(value: string): boolean {
  return value.length > 0 && value.length <= 63 && DNS_LABEL_RE.test(value);
}

export function isValidDnsSubdomain(value: string): boolean {
  return value.length > 0 && value.length <= 253 && DNS_SUBDOMAIN_RE.test(value);
}
