import React, { useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  Flex,
  FlexItem,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  SearchInput,
  Spinner,
  TextInput,
  Title,
} from '@patternfly/react-core';
import { Link, useParams } from '@router';
import {
  getFilteredPackages,
  getPackageConstraints,
  getTarget,
  getUpstreamPackages,
  patchCatalogPackages,
} from '../../api/client';
import type { CatalogPackage, CatalogSummary, PackageConstraint } from '../../api/types';
import '../../components/plugin-styles.css';
import { PageSection } from '../../components/ThemePageSection';

type CatalogBrowserParams = {
  targetName?: string;
  slug?: string;
  namespace?: string;
  imageSetName?: string;
};

type VersionConstraint = { minVersion: string; maxVersion: string };

function parsePreviousVersions(raw: string | undefined): { valid: boolean; value: number } {
  const trimmed = (raw ?? '').trim();
  if (trimmed === '') return { valid: true, value: 0 };
  if (!/^\d+$/.test(trimmed)) return { valid: false, value: 0 };
  return { valid: true, value: Number(trimmed) };
}

const versionSelectStyle: React.CSSProperties = {
  maxWidth: 90,
};

/** Extract `:tag` from a catalog source image reference for display.
 *  Falls back to the slug (which now includes the tag as `-tag`). */
function catalogDisplayLabel(slug: string, source?: string): string {
  if (!source) return slug;
  const tagMatch = source.match(/:([^:/]+)$/);
  if (!tagMatch) return slug;
  // Show base name + tag in the familiar image:tag notation.
  const base = slug.endsWith('-' + tagMatch[1]) ? slug.slice(0, -(tagMatch[1].length + 1)) : slug;
  return `${base}:${tagMatch[1]}`;
}

/** Compare dotted/dashed version strings numerically where possible. */
function compareVersions(a: string, b: string): number {
  const pa = a.split(/[.+-]/);
  const pb = b.split(/[.+-]/);
  for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
    const x = pa[i] ?? '';
    const y = pb[i] ?? '';
    const nx = Number(x);
    const ny = Number(y);
    const c = !Number.isNaN(nx) && !Number.isNaN(ny) && x !== '' && y !== '' ? nx - ny : x.localeCompare(y);
    if (c !== 0) return c;
  }
  return 0;
}

type BundleOption = { name: string; version: string };

/** All bundles of a package across its channels, newest first. Bundle names
 *  follow "<package>.v<version>" unless the channel lists an exception. */
function packageBundles(p: CatalogPackage): BundleOption[] {
  const byName = new Map<string, string>();
  for (const c of p.channels) {
    for (const v of c.versions || []) {
      const name = c.bundleNames?.[v] || `${p.name}.v${v}`;
      if (!byName.has(name)) byName.set(name, v);
    }
  }
  return [...byName.entries()]
    .map(([name, version]) => ({ name, version }))
    .sort((a, b) => compareVersions(b.version, a.version));
}

/** Return the base catalog name (without any version-tag suffix) from a slug + source pair. */
function catalogBaseName(slug: string, source?: string): string {
  if (source) {
    const tagMatch = source.match(/:([^:/]+)$/);
    if (tagMatch) {
      const suffix = '-' + tagMatch[1];
      if (slug.endsWith(suffix)) return slug.slice(0, -suffix.length);
    }
  }
  return slug;
}

export const CatalogBrowser: React.FC = () => {
  const params = useParams<CatalogBrowserParams>();
  let { targetName, slug, namespace, imageSetName } = params;
  // useNavigate from react-router v6 is not available in the OpenShift Console (which bundles v5).
  // Use the browser History API directly — react-router listens to popstate in both versions.
  const navigateTo = (url: string) => {
    window.history.pushState(null, '', url);
    window.dispatchEvent(new PopStateEvent('popstate'));
  };

  if (!targetName) {
    const m = window.location.pathname.match(
      /\/oc-mirror\/targets\/([^/]+)\/namespaces\/([^/]+)\/imagesets\/([^/]+)\/catalogs\/([^/]+)/,
    );
    if (m) {
      targetName = m[1];
      namespace = m[2];
      imageSetName = m[3];
      slug = m[4];
    }
  }

  const [availableImageSets, setAvailableImageSets] = useState<string[]>([]);
  const [availableCatalogs, setAvailableCatalogs] = useState<CatalogSummary[]>([]);
  // All versions of the same base catalog across all ImageSets (e.g., v4.20 and v4.21).
  const [versionCatalogs, setVersionCatalogs] = useState<CatalogSummary[]>([]);

  // Fetch target detail once to populate catalog, version, and ImageSet switchers.
  useEffect(() => {
    if (!targetName || !slug) return;
    getTarget(targetName)
      .then((t) => {
        const currentCat = t.catalogs.find((c) => c.slug === slug);

        // Version switcher: all versions of the same base catalog across all ImageSets.
        // Always populate so a version label is shown even for single-version catalogs.
        if (currentCat) {
          const base = catalogBaseName(currentCat.slug, currentCat.source);
          const allVersions = t.catalogs.filter(
            (c) => catalogBaseName(c.slug, c.source) === base,
          );
          setVersionCatalogs(allVersions);
        } else {
          setVersionCatalogs([]);
        }

        // Catalog switcher: other catalogs in the same ImageSet.
        const isData = t.imageSets.find((is) => is.name === imageSetName);
        if (isData && isData.catalogs.length > 1) {
          const summaries = isData.catalogs
            .map((s) => t.catalogs.find((c) => c.slug === s))
            .filter((c): c is CatalogSummary => c !== undefined);
          setAvailableCatalogs(summaries);
        } else {
          setAvailableCatalogs([]);
        }

        // ImageSet switcher: other ImageSets that reference this same catalog.
        if (currentCat && currentCat.imageSets.length > 1) {
          setAvailableImageSets(currentCat.imageSets);
        } else {
          setAvailableImageSets([]);
        }
      })
      .catch(() => {/* non-critical — switchers just won't show */});
  }, [targetName, slug, imageSetName]);

  const [upstream, setUpstream] = useState<CatalogPackage[]>([]);
  const [imported, setImported] = useState<Set<string>>(new Set());
  // importedChannels[pkgName] = Set of channel names explicitly selected.
  // If absent for an imported package → all channels are included.
  const [importedChannels, setImportedChannels] = useState<Record<string, Set<string>>>({});
  // versionMap[packageName][channelName] = { minVersion, maxVersion }
  const [versionMap, setVersionMap] = useState<Record<string, Record<string, VersionConstraint>>>({});
  // pinnedBundles[pkgName] = bundle names pinned for the package
  // (spec packages[].bundles). Present = the package is in pinning mode,
  // which replaces channel, version, and previousVersions filters.
  const [pinnedBundles, setPinnedBundles] = useState<Record<string, Set<string>>>({});
  // defaultChannels[pkgName] = explicit spec packages[].defaultChannel override.
  const [defaultChannels, setDefaultChannels] = useState<Record<string, string>>({});
  // previousVersions[pkgName] = string input for spec packages[].previousVersions.
  const [previousVersions, setPreviousVersions] = useState<Record<string, string>>({});
  const [previousVersionsTouched, setPreviousVersionsTouched] = useState<Set<string>>(new Set());
  // packageBounds[pkgName] = package-level minVersion/maxVersion loaded from spec.
  const [packageBounds, setPackageBounds] = useState<Record<string, VersionConstraint>>({});
  const [clearedPackageBounds, setClearedPackageBounds] = useState<Set<string>>(new Set());
  // Packages present in ImageSet spec constraints but absent from the upstream catalog listing.
  const [unknownConstraintNames, setUnknownConstraintNames] = useState<string[]>([]);
  const [reloadCounter, setReloadCounter] = useState(0);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [successMsg, setSuccessMsg] = useState<string | null>(null);

  // UI state
  const [search, setSearch] = useState('');
  const [selectedUp, setSelectedUp] = useState<string | null>(null);
  const [selectedFiltered, setSelectedFiltered] = useState<string | null>(null);
  const [expandedUp, setExpandedUp] = useState<Set<string>>(new Set());
  const [expandedFiltered, setExpandedFiltered] = useState<Set<string>>(new Set());
  const [dirty, setDirty] = useState(false);

  useEffect(() => {
    if (!targetName || !slug || !namespace || !imageSetName) return;
    setLoading(true);
    Promise.all([
      getUpstreamPackages(targetName, slug),
      getFilteredPackages(targetName, slug),
      getPackageConstraints(namespace, imageSetName, slug).catch(() => [] as PackageConstraint[]),
    ])
      .then(([upResp, fpResp, constraints]) => {
        setUpstream(upResp.packages);
        const upstreamNames = new Set(upResp.packages.map((p) => p.name));
        setImported(new Set(fpResp.packages.map((p) => p.name)));
        const vm: Record<string, Record<string, VersionConstraint>> = {};
        const ic: Record<string, Set<string>> = {};
        const pb: Record<string, Set<string>> = {};
        const dc: Record<string, string> = {};
        const pv: Record<string, string> = {};
        const bounds: Record<string, VersionConstraint> = {};
        const unknown: string[] = [];
        for (const pkg of constraints) {
          if (!upstreamNames.has(pkg.name)) {
            unknown.push(pkg.name);
            continue;
          }
          if (pkg.bundles && pkg.bundles.length > 0) {
            pb[pkg.name] = new Set(pkg.bundles);
          }
          if (pkg.defaultChannel) {
            dc[pkg.name] = pkg.defaultChannel;
          }
          if (pkg.previousVersions !== undefined && pkg.previousVersions !== null && pkg.previousVersions > 0) {
            pv[pkg.name] = String(pkg.previousVersions);
          }
          if (pkg.minVersion || pkg.maxVersion) {
            bounds[pkg.name] = {
              minVersion: pkg.minVersion || '',
              maxVersion: pkg.maxVersion || '',
            };
          }
          // If the package has an explicit channel list, those are the only
          // channels selected (not all channels).
          if (pkg.channels && pkg.channels.length > 0) {
            ic[pkg.name] = new Set(pkg.channels.map((ch: { name: string }) => ch.name));
          }
          for (const ch of pkg.channels || []) {
            if (ch.minVersion || ch.maxVersion) {
              if (!vm[pkg.name]) vm[pkg.name] = {};
              vm[pkg.name][ch.name] = {
                minVersion: ch.minVersion || '',
                maxVersion: ch.maxVersion || '',
              };
            }
          }
        }
        setVersionMap(vm);
        setImportedChannels(ic);
        setPinnedBundles(pb);
        setDefaultChannels(dc);
        setPreviousVersions(pv);
        setPreviousVersionsTouched(new Set());
        setPackageBounds(bounds);
        setClearedPackageBounds(new Set());
        setUnknownConstraintNames(unknown);
        setDirty(false);
      })
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  }, [targetName, slug, namespace, imageSetName, reloadCounter]);

  const visibleUpstream = useMemo(
    () =>
      upstream.filter(
        (p) =>
          !search ||
          p.name.toLowerCase().includes(search.toLowerCase()) ||
          (p.description || '').toLowerCase().includes(search.toLowerCase()),
      ),
    [upstream, search],
  );

  const dropPin = (name: string) =>
    setPinnedBundles((prev) => {
      if (!(name in prev)) return prev;
      const n = { ...prev };
      delete n[name];
      return n;
    });

  const togglePinning = (name: string) => {
    if (name in pinnedBundles) {
      dropPin(name);
    } else {
      // Pinning replaces channel, version, and previousVersions filters for the package.
      setPinnedBundles((prev) => ({ ...prev, [name]: new Set() }));
      setImportedChannels((prev) => { const n = { ...prev }; delete n[name]; return n; });
      setVersionMap((prev) => { const n = { ...prev }; delete n[name]; return n; });
      setPackageBounds((prev) => { const n = { ...prev }; delete n[name]; return n; });
      setClearedPackageBounds((prev) => new Set([...prev, name]));
      setPreviousVersions((prev) => { const n = { ...prev }; delete n[name]; return n; });
      setPreviousVersionsTouched((prev) => new Set([...prev, name]));
    }
    setDirty(true);
  };

  const setPackageDefaultChannel = (pkgName: string, channelName: string) => {
    setDefaultChannels((prev) => {
      const next = { ...prev };
      if (!channelName) delete next[pkgName];
      else next[pkgName] = channelName;
      return next;
    });
    setDirty(true);
  };

  const setPackagePreviousVersions = (pkgName: string, value: string) => {
    setPreviousVersions((prev) => ({ ...prev, [pkgName]: value }));
    setPreviousVersionsTouched((prev) => new Set([...prev, pkgName]));
    setDirty(true);
  };

  const clearPackageVersionBounds = (pkgName: string) => {
    setPackageBounds((prev) => { const n = { ...prev }; delete n[pkgName]; return n; });
    setClearedPackageBounds((prev) => new Set([...prev, pkgName]));
    setDirty(true);
  };

  const toggleBundle = (pkgName: string, bundleName: string) => {
    setPinnedBundles((prev) => {
      const next = new Set(prev[pkgName] || []);
      if (next.has(bundleName)) next.delete(bundleName);
      else next.add(bundleName);
      return { ...prev, [pkgName]: next };
    });
    setDirty(true);
  };

  const importPackage = (name: string) => {
    setImported((prev) => new Set([...prev, name]));
    // Whole-package import — clear any per-channel filter so all channels are included.
    setImportedChannels((prev) => { const n = { ...prev }; delete n[name]; return n; });
    setDirty(true);
  };

  const importChannel = (pkgName: string, channelName: string) => {
    setImported((prev) => new Set([...prev, pkgName]));
    dropPin(pkgName);
    setPreviousVersions((prev) => {
      if (!prev[pkgName] || prev[pkgName] === '0') return prev;
      const n = { ...prev };
      delete n[pkgName];
      return n;
    });
    setPreviousVersionsTouched((prev) => new Set([...prev, pkgName]));
    setImportedChannels((prev) => {
      const existing = prev[pkgName];
      if (existing === undefined) {
        // Package not yet imported — start with just this one channel.
        return { ...prev, [pkgName]: new Set([channelName]) };
      }
      // Package already imported with a specific channel set — add to it.
      return { ...prev, [pkgName]: new Set([...existing, channelName]) };
    });
    setDirty(true);
  };

  const removePackage = (name: string) => {
    setImported((prev) => {
      const next = new Set(prev);
      next.delete(name);
      return next;
    });
    setImportedChannels((prev) => { const n = { ...prev }; delete n[name]; return n; });
    setDefaultChannels((prev) => { const n = { ...prev }; delete n[name]; return n; });
    setPreviousVersions((prev) => { const n = { ...prev }; delete n[name]; return n; });
    if (packageBounds[name]) {
      setClearedPackageBounds((prev) => new Set([...prev, name]));
    }
    setPackageBounds((prev) => { const n = { ...prev }; delete n[name]; return n; });
    dropPin(name);
    if (selectedFiltered === name) setSelectedFiltered(null);
    setDirty(true);
  };

  const removeChannel = (pkgName: string, channelName: string) => {
    setImportedChannels((prev) => {
      const existing = prev[pkgName];
      let next: Set<string>;
      if (!existing || existing.size === 0) {
        // Package was "all channels" — convert to "all channels except this one".
        const pkg = upstream.find((p) => p.name === pkgName);
        if (!pkg) return prev;
        next = new Set(pkg.channels.map((c) => c.name).filter((n) => n !== channelName));
      } else {
        next = new Set(existing);
        next.delete(channelName);
      }
      if (next.size === 0) {
        // No channels left — remove the whole package.
        setImported((p2) => { const s = new Set(p2); s.delete(pkgName); return s; });
        setDefaultChannels((p2) => { const n = { ...p2 }; delete n[pkgName]; return n; });
        setPreviousVersions((p2) => { const n = { ...p2 }; delete n[pkgName]; return n; });
        if (packageBounds[pkgName]) {
          setClearedPackageBounds((p2) => new Set([...p2, pkgName]));
        }
        setPackageBounds((p2) => { const n = { ...p2 }; delete n[pkgName]; return n; });
        if (selectedFiltered === pkgName) setSelectedFiltered(null);
        const n = { ...prev }; delete n[pkgName]; return n;
      }
      return { ...prev, [pkgName]: next };
    });
    setDirty(true);
  };

  const importAll = () => {
    setImported(new Set(upstream.map((p) => p.name)));
    setImportedChannels({});
    setPinnedBundles({});
    setDirty(true);
  };

  const removeAll = () => {
    setImported(new Set());
    setImportedChannels({});
    setPinnedBundles({});
    setDefaultChannels({});
    setPreviousVersions({});
    const boundedNames = Object.keys(packageBounds);
    if (boundedNames.length > 0) {
      setClearedPackageBounds((prev) => new Set([...prev, ...boundedNames]));
    }
    setPackageBounds({});
    setSelectedFiltered(null);
    setDirty(true);
  };

  const setVersionConstraint = (
    pkgName: string,
    channelName: string,
    field: 'minVersion' | 'maxVersion',
    value: string,
  ) => {
    setVersionMap((prev) => {
      const pkg = prev[pkgName] || {};
      const ch = pkg[channelName] || { minVersion: '', maxVersion: '' };
      return { ...prev, [pkgName]: { ...pkg, [channelName]: { ...ch, [field]: value } } };
    });
    if (value) {
      setPreviousVersions((prev) => {
        if (!prev[pkgName] || prev[pkgName] === '0') return prev;
        const n = { ...prev };
        delete n[pkgName];
        return n;
      });
      setPreviousVersionsTouched((prev) => new Set([...prev, pkgName]));
    }
    setDirty(true);
  };

  const isPackageHeadsOnly = (pkgName: string): boolean => {
    if (pkgName in pinnedBundles) return false;
    if ((importedChannels[pkgName]?.size ?? 0) > 0) return false;
    const chConstraints = versionMap[pkgName] || {};
    if (Object.values(chConstraints).some((v) => Boolean(v.minVersion || v.maxVersion))) return false;
    const bounds = packageBounds[pkgName];
    if (bounds && (bounds.minVersion || bounds.maxVersion)) return false;
    return true;
  };

  const handleSave = async () => {
    if (!namespace || !imageSetName || !slug) return;
    const emptyPins = importedPackages.filter((p) => pinnedBundles[p.name]?.size === 0).map((p) => p.name);
    if (emptyPins.length > 0) {
      setError(`Select at least one bundle to pin for: ${emptyPins.join(', ')} (or turn pinning off).`);
      return;
    }
    const invalidRetention = importedPackages
      .filter((p) => isPackageHeadsOnly(p.name) && !parsePreviousVersions(previousVersions[p.name]).valid)
      .map((p) => p.name);
    if (invalidRetention.length > 0) {
      setError(`Previous versions must be a whole number (0 or greater) for: ${invalidRetention.join(', ')}.`);
      return;
    }
    setSaving(true);
    setError(null);
    setSuccessMsg(null);
    const packages: PackageConstraint[] = importedPackages.map((p) => {
      const defaultChannel = defaultChannels[p.name] ?? '';
      const pins = pinnedBundles[p.name];
      if (pins && pins.size > 0) {
        return {
          name: p.name,
          bundles: [...pins].sort(),
          channels: [],
          minVersion: '',
          maxVersion: '',
          previousVersions: 0,
          defaultChannel,
        };
      }
      const pkgConstraints = versionMap[p.name] || {};
      const selectedChans = importedChannels[p.name];
      let channels: Array<{ name: string; minVersion?: string; maxVersion?: string }>;
      if (selectedChans && selectedChans.size > 0) {
        // Specific channels selected — send all of them with any version constraints.
        channels = [...selectedChans].map((chName) => ({
          name: chName,
          minVersion: pkgConstraints[chName]?.minVersion || undefined,
          maxVersion: pkgConstraints[chName]?.maxVersion || undefined,
        }));
      } else {
        // All channels included — only attach version constraints where set.
        channels = p.channels
          .filter((c) => pkgConstraints[c.name]?.minVersion || pkgConstraints[c.name]?.maxVersion)
          .map((c) => ({
            name: c.name,
            minVersion: pkgConstraints[c.name]?.minVersion || undefined,
            maxVersion: pkgConstraints[c.name]?.maxVersion || undefined,
          }));
      }
      const entry: PackageConstraint = {
        name: p.name,
        channels,
        defaultChannel,
        // An explicit empty list clears a pin the package may have had.
        bundles: [],
      };
      if (clearedPackageBounds.has(p.name)) {
        entry.minVersion = '';
        entry.maxVersion = '';
      }
      const parsedPV = parsePreviousVersions(previousVersions[p.name]);
      if (isPackageHeadsOnly(p.name)) {
        entry.previousVersions = parsedPV.value;
      } else if (previousVersionsTouched.has(p.name) || parsedPV.value === 0) {
        entry.previousVersions = 0;
      }
      return entry;
    });
    // Preserve packages defined in the spec that are not present in the upstream listing.
    for (const name of unknownConstraintNames) {
      packages.push({ name });
    }
    const exclude = upstream.filter((p) => !imported.has(p.name)).map((p) => p.name);
    try {
      await patchCatalogPackages(namespace, imageSetName, slug, { packages, exclude });
      setDirty(false);
      setPreviousVersionsTouched(new Set());
      setClearedPackageBounds(new Set());
      setSuccessMsg(`Saved — ${packages.length} packages included, ${exclude.length} excluded.`);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setSaving(false);
    }
  };

  const toggleExpandUp = (name: string) => {
    setExpandedUp((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  };

  const toggleExpandFiltered = (name: string) => {
    setExpandedFiltered((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  };

  if (loading) return <PageSection><Spinner /></PageSection>;

  const importedPackages = upstream.filter((p) => imported.has(p.name));

  // Returns the channels to display in the filtered pane for an imported package.
  // If only specific channels were selected, returns only those; otherwise all.
  const getImportedChannels = (p: CatalogPackage) => {
    const sel = importedChannels[p.name];
    if (!sel || sel.size === 0) return p.channels;
    return p.channels.filter((c) => sel.has(c.name));
  };

  // True when a specific channel of a package is already part of the import selection.
  const isChannelAdded = (pkgName: string, channelName: string): boolean => {
    if (!imported.has(pkgName)) return false;
    const sel = importedChannels[pkgName];
    if (!sel || sel.size === 0) return true; // whole package = all channels included
    return sel.has(channelName);
  };

  const selectedUpPkg = upstream.find((p) => p.name === selectedUp);
  const selectedFiltPkg = importedPackages.find((p) => p.name === selectedFiltered);

  return (
    <>
      <PageSection style={{ paddingBottom: 0, borderBottom: '1px solid var(--pf-v6-global--BorderColor--100)' }}>
        <div style={{ marginBottom: 6 }}>
          <Link to={`/oc-mirror/targets/${targetName}`} style={{ fontSize: 13 }}>
            ← Back to {targetName}
          </Link>
        </div>
        <div className="mirror-row" style={{ marginBottom: 8 }}>
          <Title headingLevel="h1">{slug}</Title>
          <div className="mirror-spacer" />
          {dirty && (
            <Button
              variant="primary"
              onClick={handleSave}
              isDisabled={saving}
              isLoading={saving}
            >
              Save changes
            </Button>
          )}
        </div>
        <p style={{ margin: '0 0 12px', color: 'var(--pf-v6-global--Color--200)', fontSize: 13 }}>
          {versionCatalogs.length > 1 ? (
            <>
              Version{' '}
              <select
                value={slug}
                onChange={(e) => {
                  const newSlug = e.target.value;
                  const targetCat = versionCatalogs.find((c) => c.slug === newSlug);
                  const targetIS = targetCat?.imageSets[0] || imageSetName || '';
                  navigateTo(`/oc-mirror/targets/${targetName}/namespaces/${namespace}/imagesets/${targetIS}/catalogs/${newSlug}`);
                }}
                className="mirror-native-select"
                aria-label="Switch version"
              >
                {versionCatalogs.map((c) => (
                  <option key={c.slug} value={c.slug}>{catalogDisplayLabel(c.slug, c.source)}</option>
                ))}
              </select>
              {' · '}
            </>
          ) : versionCatalogs.length === 1 ? (
            <>
              Version{' '}
              <span className="mirror-tag">
                {versionCatalogs[0].source?.match(/:([^:/]+)$/)?.[1] || versionCatalogs[0].slug}
              </span>
              {' · '}
            </>
          ) : null}
          {availableCatalogs.length > 1 ? (
            <>
              Catalog{' '}
              <select
                value={slug}
                onChange={(e) => navigateTo(`/oc-mirror/targets/${targetName}/namespaces/${namespace}/imagesets/${imageSetName}/catalogs/${e.target.value}`)}
                className="mirror-native-select"
                aria-label="Switch catalog"
              >
                {availableCatalogs.map((c) => (
                  <option key={c.slug} value={c.slug}>{catalogDisplayLabel(c.slug, c.source)}</option>
                ))}
              </select>
              {' · '}
            </>
          ) : null}
          Package filter for ImageSet{' '}
          {availableImageSets.length > 1 ? (
            <select
              value={imageSetName}
              onChange={(e) => navigateTo(`/oc-mirror/targets/${targetName}/namespaces/${namespace}/imagesets/${e.target.value}/catalogs/${slug}`)}
              className="mirror-native-select"
              aria-label="Switch ImageSet"
            >
              {availableImageSets.map((is) => (
                <option key={is} value={is}>{is}</option>
              ))}
            </select>
          ) : (
            <span className="mirror-tag">{imageSetName}</span>
          )}
        </p>
      </PageSection>

      <PageSection>
        {error && (
          <Alert variant="danger" title="Error" isInline style={{ marginBottom: 12 }}>{error}</Alert>
        )}
        {successMsg && (
          <Alert variant="success" title="Saved" isInline style={{ marginBottom: 12 }}>{successMsg}</Alert>
        )}

        <div className="mirror-dual">
          {/* ── Upstream pane ── */}
          <div className="mirror-dual-pane">
            <div className="mirror-dual-pane__header">
              <h3>Available packages</h3>
              <span style={{ fontSize: 12, color: 'var(--pf-v6-global--Color--200)' }}>
                {visibleUpstream.length} packages
              </span>
            </div>
            <div style={{ padding: '8px 12px', borderBottom: '1px solid var(--pf-v6-global--BorderColor--100)' }}>
              <SearchInput
                placeholder="Filter packages…"
                value={search}
                onChange={(_e, v) => setSearch(v)}
                onClear={() => setSearch('')}
              />
            </div>
            <div className="mirror-dual-pane__body">
              {visibleUpstream.map((p) => {
                const isImported = imported.has(p.name);
                const expanded = expandedUp.has(p.name);
                return (
                  <React.Fragment key={p.name}>
                    <div
                      className={`mirror-dual-row${selectedUp === p.name ? ' mirror-dual-row--selected' : ''}`}
                      onClick={() => setSelectedUp(p.name)}
                    >
                      <button
                        style={{
                          background: 'none',
                          border: 'none',
                          cursor: 'pointer',
                          padding: 0,
                          fontSize: 12,
                          color: 'var(--pf-v6-global--Color--200)',
                          transform: expanded ? 'rotate(90deg)' : 'none',
                          transition: 'transform 100ms',
                          width: 20,
                          height: 20,
                          display: 'grid',
                          placeItems: 'center',
                        }}
                        onClick={(e) => { e.stopPropagation(); toggleExpandUp(p.name); }}
                        aria-label={expanded ? 'Collapse' : 'Expand'}
                      >
                        ▶
                      </button>
                      <div>
                        <div className="mirror-dual-row__name">
                          {p.name}
                          {isImported && (
                            <span className="mirror-tag" style={{ marginLeft: 6, borderColor: 'var(--pf-v6-global--success-color--100)' }}>
                              imported
                            </span>
                          )}
                        </div>
                        <div className="mirror-dual-row__meta">
                          {p.channels.length} channels · default: <code style={{ fontSize: 10 }}>{p.defaultChannel}</code>
                        </div>
                      </div>
                      <Button
                        variant="secondary"
                        size="sm"
                        isDisabled={isImported}
                        onClick={(e) => { e.stopPropagation(); importPackage(p.name); }}
                        title={isImported ? 'Already imported' : 'Import package'}
                      >
                        Import
                      </Button>
                    </div>
                    {expanded && p.channels.map((c) => {
                      const uniqueVersions = c.versions && c.versions.length > 0 ? c.versions : [];
                      const versionsAvailable = uniqueVersions.length > 0;
                      const displayVersions = !versionsAvailable
                        ? `${c.entries.length} bundle(s) — versions unavailable`
                        : uniqueVersions.length > 5
                          ? `${uniqueVersions.slice(0, 5).join(', ')} +${uniqueVersions.length - 5} more`
                          : uniqueVersions.join(', ');
                      const chAdded = isChannelAdded(p.name, c.name);
                      return (
                        <div key={c.name} className="mirror-dual-channel">
                          <span className="mirror-dual-channel__dot" />
                          <div>
                            <div style={{ fontWeight: 500 }}>{c.name}</div>
                            <div style={{ color: 'var(--pf-v6-global--Color--200)', fontSize: 10 }}>
                              {displayVersions}
                            </div>
                          </div>
                          {chAdded ? (
                            <button
                              style={{
                                background: 'none',
                                border: 'none',
                                cursor: 'pointer',
                                padding: '0 2px',
                                fontSize: 14,
                                color: 'var(--pf-v6-global--danger-color--100)',
                                lineHeight: 1,
                              }}
                              onClick={() => removeChannel(p.name, c.name)}
                              title="Remove channel"
                            >
                              ×
                            </button>
                          ) : (
                            <Button
                              variant="link"
                              size="sm"
                              style={{ paddingLeft: 0 }}
                              onClick={() => importChannel(p.name, c.name)}
                            >
                              + add
                            </Button>
                          )}
                        </div>
                      );
                    })}
                  </React.Fragment>
                );
              })}
            </div>
            {selectedUpPkg && (
              <div className="mirror-dual-pane__footer">
                <strong>{selectedUpPkg.name}</strong>
                {selectedUpPkg.description && (
                  <div style={{ marginTop: 4 }}>{selectedUpPkg.description}</div>
                )}
                <dl className="mirror-kv" style={{ marginTop: 6, fontSize: 12 }}>
                  <dt>Default channel</dt><dd><code style={{ fontSize: 11 }}>{selectedUpPkg.defaultChannel}</code></dd>
                  <dt>Channels</dt><dd>{selectedUpPkg.channels.length}</dd>
                </dl>
              </div>
            )}
          </div>

          {/* ── Action buttons ── */}
          <div className="mirror-dual-actions">
            <button
              className="mirror-dual-action-btn"
              disabled={!selectedUp || imported.has(selectedUp)}
              onClick={() => selectedUp && importPackage(selectedUp)}
              title="Import selected →"
            >
              ›
            </button>
            <button
              className="mirror-dual-action-btn"
              onClick={importAll}
              title="Import all »"
            >
              »
            </button>
            <div className="mirror-dual-spacer" />
            <button
              className="mirror-dual-action-btn"
              disabled={!selectedFiltered}
              onClick={() => selectedFiltered && removePackage(selectedFiltered)}
              title="← Remove selected"
            >
              ‹
            </button>
            <button
              className="mirror-dual-action-btn"
              disabled={imported.size === 0}
              onClick={removeAll}
              title="«Remove all"
            >
              «
            </button>
          </div>

          {/* ── Filtered / imported pane ── */}
          <div className="mirror-dual-pane">
            <div className="mirror-dual-pane__header">
              <h3>Selected packages</h3>
              <span style={{ fontSize: 12, color: 'var(--pf-v6-global--Color--200)' }}>
                {importedPackages.length} packages
              </span>
            </div>
            <div className="mirror-dual-pane__body">
              {importedPackages.length === 0 && (
                <div style={{ padding: 32, textAlign: 'center', color: 'var(--pf-v6-global--Color--200)', fontSize: 13 }}>
                  No packages selected yet. Choose packages on the left to include them in the mirror.
                </div>
              )}
              {importedPackages.map((p) => {
                const expanded = expandedFiltered.has(p.name);
                const isPinned = p.name in pinnedBundles;
                const headsOnly = isPackageHeadsOnly(p.name);
                const dcOverride = defaultChannels[p.name] ?? '';
                const pvRaw = previousVersions[p.name] ?? '';
                const pvParsed = parsePreviousVersions(pvRaw);
                const bounds = packageBounds[p.name];
                const hasBounds = Boolean(bounds && (bounds.minVersion || bounds.maxVersion));
                const activeChannels = isPinned ? p.channels : getImportedChannels(p);
                const activeChannelNames = activeChannels.map((c) => c.name);
                const dcMissingFromSelection = Boolean(
                  dcOverride && !isPinned && activeChannelNames.length > 0 && !activeChannelNames.includes(dcOverride),
                );
                const dcSelectOptions = dcOverride && !activeChannelNames.includes(dcOverride)
                  ? [dcOverride, ...activeChannelNames]
                  : activeChannelNames;

                return (
                  <React.Fragment key={p.name}>
                    <div
                      className={`mirror-dual-row${selectedFiltered === p.name ? ' mirror-dual-row--selected' : ''}`}
                      onClick={() => setSelectedFiltered(p.name)}
                    >
                      <button
                        style={{
                          background: 'none',
                          border: 'none',
                          cursor: 'pointer',
                          padding: 0,
                          fontSize: 12,
                          color: 'var(--pf-v6-global--Color--200)',
                          transform: expanded ? 'rotate(90deg)' : 'none',
                          transition: 'transform 100ms',
                          width: 20,
                          height: 20,
                          display: 'grid',
                          placeItems: 'center',
                        }}
                        onClick={(e) => { e.stopPropagation(); toggleExpandFiltered(p.name); }}
                        aria-label={expanded ? 'Collapse' : 'Expand'}
                      >
                        ▶
                      </button>
                      <div>
                        <div className="mirror-dual-row__name">{p.name}</div>
                        <div className="mirror-dual-row__meta">
                          {isPinned ? (
                            <>
                              {pinnedBundles[p.name].size} bundle(s) pinned
                              {dcOverride && <> · default: <code style={{ fontSize: 10 }}>{dcOverride}</code></>}
                            </>
                          ) : (
                            <>
                              {activeChannels.length === p.channels.length
                                ? `${p.channels.length} channels`
                                : `${activeChannels.length}/${p.channels.length} channels`}
                              {headsOnly && pvParsed.valid && pvParsed.value > 0 && ` · head + ${pvParsed.value} prev`}
                              {' · '}
                              {dcOverride ? (
                                <>default override: <code style={{ fontSize: 10 }}>{dcOverride}</code></>
                              ) : (
                                <>default: <code style={{ fontSize: 10 }}>{p.defaultChannel}</code></>
                              )}
                            </>
                          )}
                        </div>
                      </div>
                      <button
                        style={{
                          background: 'none',
                          border: 'none',
                          cursor: 'pointer',
                          padding: '0 4px',
                          fontSize: 16,
                          color: 'var(--pf-v6-global--danger-color--100)',
                          lineHeight: 1,
                        }}
                        onClick={(e) => { e.stopPropagation(); removePackage(p.name); }}
                        title="Remove"
                      >
                        ×
                      </button>
                    </div>
                    {expanded && (
                      <div
                        className="mirror-dual-channel"
                        style={{ gridTemplateColumns: '20px 1fr', alignItems: 'start' }}
                        onClick={(e) => e.stopPropagation()}
                      >
                        <span />
                        <div style={{ display: 'grid', gap: 10 }}>
                          <Checkbox
                            id={`pkg-pin-${p.name}`}
                            label="Pin specific bundles"
                            description="Selects exact bundles by name. Replaces channel filters, version ranges, and previous versions."
                            isChecked={isPinned}
                            onChange={() => togglePinning(p.name)}
                          />

                          <Flex gap={{ default: 'gapMd' }} flexWrap={{ default: 'wrap' }} alignItems={{ default: 'alignItemsFlexStart' }}>
                            <FlexItem style={{ minWidth: 180, flex: '1 1 180px' }}>
                              <FormGroup label="Default channel" fieldId={`pkg-default-channel-${p.name}`}>
                                <Flex gap={{ default: 'gapXs' }} alignItems={{ default: 'alignItemsCenter' }}>
                                  <FlexItem grow={{ default: 'grow' }}>
                                    <FormSelect
                                      id={`pkg-default-channel-${p.name}`}
                                      aria-label={`Default channel for ${p.name}`}
                                      value={dcOverride}
                                      onChange={(_e, v) => setPackageDefaultChannel(p.name, v)}
                                    >
                                      <FormSelectOption
                                        value=""
                                        label={`Catalog default (${p.defaultChannel || 'none'})`}
                                      />
                                      {dcSelectOptions.map((chName) => (
                                        <FormSelectOption key={chName} value={chName} label={chName} />
                                      ))}
                                    </FormSelect>
                                  </FlexItem>
                                  {dcOverride && (
                                    <FlexItem>
                                      <Button
                                        variant="link"
                                        size="sm"
                                        isInline
                                        onClick={() => setPackageDefaultChannel(p.name, '')}
                                      >
                                        Reset
                                      </Button>
                                    </FlexItem>
                                  )}
                                </Flex>
                                {dcMissingFromSelection && (
                                  <FormHelperText>
                                    <HelperText>
                                      <HelperTextItem variant="warning">
                                        Channel &ldquo;{dcOverride}&rdquo; is not among the selected channels; the catalog builder will repoint it if filtered out.
                                      </HelperTextItem>
                                    </HelperText>
                                  </FormHelperText>
                                )}
                              </FormGroup>
                            </FlexItem>

                            <FlexItem style={{ minWidth: 170, flex: '1 1 170px' }}>
                              <FormGroup label="Previous versions" fieldId={`pkg-prev-versions-${p.name}`}>
                                <Flex gap={{ default: 'gapXs' }} alignItems={{ default: 'alignItemsCenter' }}>
                                  <FlexItem grow={{ default: 'grow' }}>
                                    <TextInput
                                      id={`pkg-prev-versions-${p.name}`}
                                      aria-label={`Previous versions for ${p.name}`}
                                      type="number"
                                      min={0}
                                      step={1}
                                      placeholder="0 (head only)"
                                      value={pvRaw}
                                      isDisabled={!headsOnly}
                                      validated={headsOnly && !pvParsed.valid ? 'error' : 'default'}
                                      onChange={(_e, v) => setPackagePreviousVersions(p.name, v)}
                                    />
                                  </FlexItem>
                                  {pvRaw !== '' && pvRaw !== '0' && (
                                    <FlexItem>
                                      <Button
                                        variant="link"
                                        size="sm"
                                        isInline
                                        onClick={() => setPackagePreviousVersions(p.name, '0')}
                                      >
                                        Reset
                                      </Button>
                                    </FlexItem>
                                  )}
                                </Flex>
                                <FormHelperText>
                                  <HelperText>
                                    {headsOnly ? (
                                      <HelperTextItem variant={!pvParsed.valid ? 'error' : 'default'}>
                                        {!pvParsed.valid
                                          ? 'Must be a whole number (0 or greater).'
                                          : 'Older versions before each channel head to retain (0 = head only).'}
                                      </HelperTextItem>
                                    ) : (
                                      <HelperTextItem variant={pvParsed.value > 0 ? 'warning' : 'default'}>
                                        {isPinned
                                          ? 'Cannot be combined with pinned bundles.'
                                          : 'Applies only in heads-only mode (all channels, no version ranges).'}
                                      </HelperTextItem>
                                    )}
                                  </HelperText>
                                </FormHelperText>
                              </FormGroup>
                            </FlexItem>
                          </Flex>

                          {hasBounds && (
                            <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
                              <FlexItem>
                                <span style={{ fontSize: 11, color: 'var(--pf-v6-global--Color--200)' }}>
                                  Package version range from spec: {bounds?.minVersion || 'any'} – {bounds?.maxVersion || 'any'}
                                </span>
                              </FlexItem>
                              <FlexItem>
                                <Button
                                  variant="link"
                                  size="sm"
                                  isInline
                                  onClick={() => clearPackageVersionBounds(p.name)}
                                >
                                  Clear range
                                </Button>
                              </FlexItem>
                            </Flex>
                          )}
                        </div>
                      </div>
                    )}
                    {expanded && pinnedBundles[p.name] && (() => {
                      const pins = pinnedBundles[p.name];
                      const options = packageBundles(p);
                      // Pinned names not (or no longer) in the catalog listing stay visible.
                      const known = new Set(options.map((o) => o.name));
                      const extra = [...pins].filter((n) => !known.has(n)).map((n) => ({ name: n, version: '' }));
                      const all = [...extra, ...options];
                      return (
                        <div
                          className="mirror-dual-channel"
                          style={{ gridTemplateColumns: '20px 1fr', alignItems: 'start' }}
                          onClick={(e) => e.stopPropagation()}
                        >
                          <span />
                          <div style={{ maxHeight: 220, overflowY: 'auto', display: 'grid', gap: 4 }}>
                            {all.length === 0 && (
                              <span style={{ color: 'var(--pf-v6-global--Color--200)' }}>No bundle versions available for this package.</span>
                            )}
                            {all.map((b) => (
                              <Checkbox
                                key={b.name}
                                id={`pkg-bundle-${p.name}-${b.name}`}
                                isChecked={pins.has(b.name)}
                                onChange={() => toggleBundle(p.name, b.name)}
                                label={
                                  <>
                                    <span>{b.version || b.name}</span>
                                    {b.version && b.name !== `${p.name}.v${b.version}` && (
                                      <code style={{ fontSize: 10, marginLeft: 6, color: 'var(--pf-v6-global--Color--200)' }}>{b.name}</code>
                                    )}
                                  </>
                                }
                              />
                            ))}
                          </div>
                        </div>
                      );
                    })()}
                    {expanded && !pinnedBundles[p.name] && getImportedChannels(p).map((c) => {
                      const uniqueVersions = c.versions && c.versions.length > 0 ? c.versions : [];
                      const versionsAvailable = uniqueVersions.length > 0;
                      const constraint = versionMap[p.name]?.[c.name] || { minVersion: '', maxVersion: '' };
                      return (
                        <div key={c.name} className="mirror-dual-channel" style={{ gridTemplateColumns: '20px 1fr auto' }}>
                          <span className="mirror-dual-channel__dot mirror-dual-channel__dot--imported" />
                          <div>
                            <div style={{ fontWeight: 500 }}>{c.name}</div>
                            <div style={{ color: 'var(--pf-v6-global--Color--200)', fontSize: 10 }}>
                              {versionsAvailable ? `${uniqueVersions.length} versions` : 'versions unavailable'}
                            </div>
                          </div>
                          <div
                            style={{ display: 'flex', gap: 4, alignItems: 'center' }}
                            onClick={(e) => e.stopPropagation()}
                          >
                            <label style={{ fontSize: 10, color: 'var(--pf-v6-global--Color--200)', whiteSpace: 'nowrap' }}>Min</label>
                            <select
                              value={constraint.minVersion}
                              onChange={(e) => setVersionConstraint(p.name, c.name, 'minVersion', e.target.value)}
                              className="mirror-native-select"
                              style={versionSelectStyle}
                              title="Minimum version (inclusive)"
                              disabled={!versionsAvailable}
                            >
                              <option value="">{versionsAvailable ? 'any' : '—'}</option>
                              {uniqueVersions.map((v) => <option key={v} value={v}>{v}</option>)}
                            </select>
                            <label style={{ fontSize: 10, color: 'var(--pf-v6-global--Color--200)', whiteSpace: 'nowrap' }}>Max</label>
                            <select
                              value={constraint.maxVersion}
                              onChange={(e) => setVersionConstraint(p.name, c.name, 'maxVersion', e.target.value)}
                              className="mirror-native-select"
                              style={versionSelectStyle}
                              title="Maximum version (inclusive)"
                              disabled={!versionsAvailable}
                            >
                              <option value="">{versionsAvailable ? 'any' : '—'}</option>
                              {uniqueVersions.map((v) => <option key={v} value={v}>{v}</option>)}
                            </select>
                            <button
                              style={{
                                background: 'none',
                                border: 'none',
                                cursor: 'pointer',
                                padding: '0 2px',
                                fontSize: 14,
                                color: 'var(--pf-v6-global--danger-color--100)',
                                lineHeight: 1,
                              }}
                              onClick={() => removeChannel(p.name, c.name)}
                              title="Remove channel"
                            >
                              ×
                            </button>
                          </div>
                        </div>
                      );
                    })}
                  </React.Fragment>
                );
              })}
            </div>
            {selectedFiltPkg && (
              <div className="mirror-dual-pane__footer">
                <strong>{selectedFiltPkg.name}</strong>
                <dl className="mirror-kv" style={{ marginTop: 6, fontSize: 12 }}>
                  <dt>Default channel</dt>
                  <dd>
                    <code style={{ fontSize: 11 }}>
                      {defaultChannels[selectedFiltPkg.name] || selectedFiltPkg.defaultChannel}
                    </code>
                    {defaultChannels[selectedFiltPkg.name] && (
                      <span style={{ marginLeft: 6, color: 'var(--pf-v6-global--Color--200)' }}>
                        (overrides {selectedFiltPkg.defaultChannel})
                      </span>
                    )}
                  </dd>
                  {isPackageHeadsOnly(selectedFiltPkg.name) && parsePreviousVersions(previousVersions[selectedFiltPkg.name]).value > 0 && (
                    <>
                      <dt>Retention</dt>
                      <dd>head + {parsePreviousVersions(previousVersions[selectedFiltPkg.name]).value} previous</dd>
                    </>
                  )}
                  <dt>Channels</dt><dd>{getImportedChannels(selectedFiltPkg).length}</dd>
                </dl>
              </div>
            )}
          </div>
        </div>

        {dirty && (
          <div style={{ marginTop: 16, display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
            <Button variant="tertiary" onClick={() => { setError(null); setReloadCounter((c) => c + 1); }}>Cancel</Button>
            <Button variant="primary" onClick={handleSave} isDisabled={saving} isLoading={saving}>
              Save changes
            </Button>
          </div>
        )}
      </PageSection>
    </>
  );
};
