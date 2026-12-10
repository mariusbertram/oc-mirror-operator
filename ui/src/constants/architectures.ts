/** Core CPU architectures shared by OpenShift release payloads and OCI manifest lists. */
export const CORE_ARCHITECTURES = ['amd64', 'arm64', 'ppc64le', 's390x'] as const;

/** CPU architectures supported by spec.mirror.architectures (OCI manifest-list children). */
export const OCI_ARCHITECTURES = [...CORE_ARCHITECTURES, 'arm', '386', 'riscv64'] as const;

/** Architecture values supported by spec.mirror.platform.architectures (release payloads). */
export const RELEASE_ARCHITECTURES = [...CORE_ARCHITECTURES, 'multi'] as const;
