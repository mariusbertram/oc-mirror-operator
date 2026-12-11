import type {
  MirrorExportMirrorSpec,
  MirrorExportOperator,
  MirrorExportSource,
  MirrorExportSpec,
} from '../../api/types';

function needsQuoting(value: string): boolean {
  if (value === '') return true;
  if (/^\s|\s$/.test(value)) return true;
  if (/^(true|false|yes|no|on|off|null|~)$/i.test(value)) return true;
  if (/^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$/.test(value)) return true;
  if (/^0x[0-9a-fA-F]+$|^0o[0-7]+$/.test(value)) return true;
  if (/[:#[\]{},&*?|>!'"%@`\\]/.test(value)) return true;
  if (/^[-?](\s|$)/.test(value)) return true;
  return false;
}

function formatScalar(value: string | number | boolean): string {
  if (typeof value === 'boolean' || typeof value === 'number') {
    return String(value);
  }
  if (value.includes('\n')) {
    return JSON.stringify(value);
  }
  return needsQuoting(value) ? JSON.stringify(value) : value;
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function serializeYaml(value: unknown, indent = 0): string {
  const pad = ' '.repeat(indent);
  if (Array.isArray(value)) {
    if (value.length === 0) return '[]';
    return value
      .map((item) => {
        if (isPlainObject(item)) {
          const entries = Object.entries(item).filter(([, v]) => v !== undefined);
          if (entries.length === 0) return `${pad}- {}`;
          const [firstKey, firstVal] = entries[0];
          const firstLine = renderKeyValue(firstKey, firstVal, indent + 2, `${pad}- `);
          const rest = entries
            .slice(1)
            .map(([k, v]) => renderKeyValue(k, v, indent + 2, ' '.repeat(indent + 2)));
          return [firstLine, ...rest].join('\n');
        }
        if (Array.isArray(item)) {
          return `${pad}-\n${serializeYaml(item, indent + 2)}`;
        }
        return `${pad}- ${formatScalar(item as string | number | boolean)}`;
      })
      .join('\n');
  }

  if (isPlainObject(value)) {
    const entries = Object.entries(value).filter(([, v]) => v !== undefined);
    if (entries.length === 0) return '{}';
    return entries
      .map(([k, v]) => renderKeyValue(k, v, indent, pad))
      .join('\n');
  }

  return formatScalar(value as string | number | boolean);
}

function renderKeyValue(key: string, value: unknown, indent: number, prefix: string): string {
  const safeKey = needsQuoting(key) ? JSON.stringify(key) : key;
  if (Array.isArray(value)) {
    if (value.length === 0) return `${prefix}${safeKey}: []`;
    return `${prefix}${safeKey}:\n${serializeYaml(value, indent + 2)}`;
  }
  if (isPlainObject(value)) {
    const entries = Object.entries(value).filter(([, v]) => v !== undefined);
    if (entries.length === 0) return `${prefix}${safeKey}: {}`;
    return `${prefix}${safeKey}:\n${serializeYaml(value, indent + 2)}`;
  }
  return `${prefix}${safeKey}: ${formatScalar(value as string | number | boolean)}`;
}

export function cleanMirrorExportSpec(spec: MirrorExportSpec): MirrorExportSpec {
  const cleanedDest = {
    registry: spec.destination.registry.trim(),
    ...(spec.destination.insecure ? { insecure: true } : {}),
    ...(spec.destination.maxNestedPaths ? { maxNestedPaths: spec.destination.maxNestedPaths } : {}),
  };

  let cleanedSource: MirrorExportSource | undefined;
  if (spec.source) {
    const registry = spec.source.registry?.trim() || undefined;
    const authSecret = spec.source.authSecret?.trim() || undefined;
    const insecure = spec.source.insecure || undefined;
    const caName = spec.source.caBundle?.configMapName?.trim() || '';
    const caKey = spec.source.caBundle?.key?.trim() || '';
    const caBundle = caName || caKey
      ? { configMapName: caName, ...(caKey ? { key: caKey } : {}) }
      : undefined;
    if (registry || authSecret || insecure || caBundle) {
      cleanedSource = {
        ...(registry ? { registry } : {}),
        ...(insecure ? { insecure: true } : {}),
        ...(authSecret ? { authSecret } : {}),
        ...(caBundle ? { caBundle } : {}),
      };
    }
  }

  const m = spec.mirror ?? {};
  const cleanedMirror: MirrorExportMirrorSpec = {};

  if (m.platform) {
    const channels = (m.platform.channels ?? [])
      .filter((ch) => ch.name.trim() !== '')
      .map((ch) => ({
        name: ch.name.trim(),
        ...(ch.type && ch.type !== 'ocp' ? { type: ch.type } : ch.type ? { type: ch.type } : {}),
        ...(ch.minVersion?.trim() ? { minVersion: ch.minVersion.trim() } : {}),
        ...(ch.maxVersion?.trim() ? { maxVersion: ch.maxVersion.trim() } : {}),
        ...(ch.shortestPath ? { shortestPath: true } : {}),
        ...(ch.full ? { full: true } : {}),
        ...(ch.skipSignatureVerification ? { skipSignatureVerification: true } : {}),
      }));
    const archs = (m.platform.architectures ?? []).filter(Boolean);
    const hasPlatform =
      Boolean(m.platform.graph) ||
      Boolean(m.platform.kubeVirtContainer) ||
      Boolean(m.platform.release) ||
      channels.length > 0 ||
      archs.length > 0;
    if (hasPlatform) {
      cleanedMirror.platform = {
        ...(m.platform.graph ? { graph: true } : {}),
        ...(m.platform.kubeVirtContainer ? { kubeVirtContainer: true } : {}),
        ...(archs.length > 0 ? { architectures: archs } : {}),
        ...(channels.length > 0 ? { channels } : {}),
        ...(m.platform.release ? { release: m.platform.release } : {}),
      };
    }
  }

  const operators: MirrorExportOperator[] = (m.operators ?? [])
    .filter((op) => op.catalog.trim() !== '')
    .map((op) => {
      const packages = (op.packages ?? [])
        .filter((p) => p.name.trim() !== '')
        .map((p) => {
          const channels = (p.channels ?? [])
            .filter((c) => c.name.trim() !== '')
            .map((c) => ({
              name: c.name.trim(),
              ...(c.minVersion?.trim() ? { minVersion: c.minVersion.trim() } : {}),
              ...(c.maxVersion?.trim() ? { maxVersion: c.maxVersion.trim() } : {}),
            }));
          const bundles = (p.bundles ?? [])
            .filter((b) => b.name.trim() !== '')
            .map((b) => ({ name: b.name.trim() }));
          return {
            name: p.name.trim(),
            ...(channels.length > 0 ? { channels } : {}),
            ...(p.defaultChannel?.trim() ? { defaultChannel: p.defaultChannel.trim() } : {}),
            ...(p.previousVersions ? { previousVersions: p.previousVersions } : {}),
            ...(p.minVersion?.trim() ? { minVersion: p.minVersion.trim() } : {}),
            ...(p.maxVersion?.trim() ? { maxVersion: p.maxVersion.trim() } : {}),
            ...(bundles.length > 0 ? { bundles } : {}),
          };
        });
      return {
        catalog: op.catalog.trim(),
        ...(op.targetCatalog?.trim() ? { targetCatalog: op.targetCatalog.trim() } : {}),
        ...(op.targetTag?.trim() ? { targetTag: op.targetTag.trim() } : {}),
        ...(op.full ? { full: true } : {}),
        ...(op.skipDependencies ? { skipDependencies: true } : {}),
        ...(packages.length > 0 ? { packages } : {}),
        ...(op.catalogSource ? { catalogSource: op.catalogSource } : {}),
        ...(op.signatureVerification ? { signatureVerification: op.signatureVerification } : {}),
      };
    });
  if (operators.length > 0) {
    cleanedMirror.operators = operators;
  }

  const additionalImages = (m.additionalImages ?? [])
    .filter((img) => img.name.trim() !== '')
    .map((img) => ({
      name: img.name.trim(),
      ...(img.targetRepo?.trim() ? { targetRepo: img.targetRepo.trim() } : {}),
      ...(img.targetTag?.trim() ? { targetTag: img.targetTag.trim() } : {}),
    }));
  if (additionalImages.length > 0) {
    cleanedMirror.additionalImages = additionalImages;
  }

  const helmRepos = (m.helm?.repositories ?? [])
    .filter((r) => r.name.trim() !== '' || r.url.trim() !== '')
    .map((r) => ({
      name: r.name.trim(),
      url: r.url.trim(),
      charts: (r.charts ?? [])
        .filter((c) => c.name.trim() !== '')
        .map((c) => {
          const imagePaths = (c.imagePaths ?? []).map((p) => p.trim()).filter(Boolean);
          return {
            name: c.name.trim(),
            ...(c.version?.trim() ? { version: c.version.trim() } : {}),
            ...(c.path?.trim() ? { path: c.path.trim() } : {}),
            ...(imagePaths.length > 0 ? { imagePaths } : {}),
          };
        }),
    }));
  const helmLocal = m.helm?.local && m.helm.local.length > 0 ? m.helm.local : undefined;
  if (helmRepos.length > 0 || helmLocal) {
    cleanedMirror.helm = {
      ...(helmRepos.length > 0 ? { repositories: helmRepos } : {}),
      ...(helmLocal ? { local: helmLocal } : {}),
    };
  }

  const blockedImages = (m.blockedImages ?? [])
    .filter((b) => b.name.trim() !== '')
    .map((b) => ({
      name: b.name.trim(),
      ...(b.matchMode === 'Regex' ? { matchMode: 'Regex' } : {}),
    }));
  if (blockedImages.length > 0) {
    cleanedMirror.blockedImages = blockedImages;
  }

  if (m.samples && m.samples.length > 0) {
    cleanedMirror.samples = m.samples;
  }
  if (m.requireSignedImages) {
    cleanedMirror.requireSignedImages = true;
  }
  if (m.architectures && m.architectures.length > 0) {
    cleanedMirror.architectures = m.architectures;
  }
  if (m.skipMissingArchitectures) {
    cleanedMirror.skipMissingArchitectures = true;
  }

  return {
    mirror: cleanedMirror,
    ...(cleanedSource ? { source: cleanedSource } : {}),
    destination: cleanedDest,
  };
}

export function mirrorExportToYaml(name: string, namespace: string | undefined, spec: MirrorExportSpec): string {
  const cleaned = cleanMirrorExportSpec(spec);
  const metadata: Record<string, unknown> = {
    name: name.trim() || '<name>',
  };
  if (namespace && namespace.trim()) {
    metadata.namespace = namespace.trim();
  }
  const doc: Record<string, unknown> = {
    apiVersion: 'mirror.openshift.io/v1alpha1',
    kind: 'MirrorExport',
    metadata,
    spec: {
      destination: cleaned.destination,
      ...(cleaned.source ? { source: cleaned.source } : {}),
      mirror: cleaned.mirror,
    },
  };
  return serializeYaml(doc) + '\n';
}
