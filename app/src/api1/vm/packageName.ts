import type { VmPackage } from '@api1/vm';

// Every cloud/flavour kernel build folds into `linux`; the plain `linux-meta`,
// `linux-base` and `linux-firmware` sources do not (no trailing dash to match).
const LINUX_KERNEL_SOURCES = new Set([
  'linux',
  'linux-kvm',
  'linux-raspi',
  'linux-ibm',
  'linux-riscv',
  'linux-nvidia',
  'linux-realtime',
  'linux-intel',
]);
const LINUX_KERNEL_PREFIXES = [
  'linux-aws-',
  'linux-azure-',
  'linux-gcp-',
  'linux-oracle-',
  'linux-hwe-',
  'linux-ibm-',
  'linux-intel-',
  'linux-kvm-',
  'linux-lowlatency',
  'linux-meta-',
  'linux-nvidia',
  'linux-realtime-',
  'linux-riscv-',
  'linux-raspi-',
  'linux-signed-',
  'linux-restricted-modules-',
];

const canonicalSourceName = (sourceName: string) => {
  const name = sourceName.trim();
  const lower = name.toLowerCase();
  if (lower === 'kernel') return 'kernel';
  if (LINUX_KERNEL_SOURCES.has(lower) || LINUX_KERNEL_PREFIXES.some((prefix) => lower.startsWith(prefix))) return 'linux';
  return name;
};

/**
 * The package name an installed package's CVE findings are filed under — what
 * the Vulnerabilities tab's Package filter matches. Findings are grouped at the
 * source package an advisory is published for, not at each binary it built:
 * libssl3 and openssl-libs are both `openssl`, and every cloud kernel flavour is
 * `linux`. Linking by the binary name would land on "no vulnerabilities" for
 * exactly those rows.
 *
 * Mirrors canonicalVulnerablePackage in api-server/services/vmpackage/persist.go.
 * Both are tested against api-server/services/vmpackage/testdata/vulnerable_package_names.json.
 */
export const vulnerablePackageName = (pkg: Pick<VmPackage, 'name' | 'source_name' | 'source_version'>) =>
  pkg.source_name && pkg.source_version ? canonicalSourceName(pkg.source_name) : pkg.name;
