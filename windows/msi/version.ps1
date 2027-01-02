# ConvertTo-InstallerVersion is the version that the MSI and the setup program
# carry, for the version of a release. Windows Installer compares only the
# first three numbers of an MSI's version, the first two below 256 and the
# third below 65536, and upgrades only to a higher one; Burn orders the setup
# program's version the same way. The third number holds the release
# candidate: z*1000+N for x.y.z-rc.N, N from 1 to 998, and z*1000+999 for
# x.y.z:
#
#   v0.1.1-rc.17  0.1.1017
#   v0.1.1-rc.18  0.1.1018
#   v0.1.1        0.1.1999
#   v0.1.2-rc.1   0.1.2001
#
# A build after a tag, as git describe names it, has the tag's number. Any
# other version, a z above 64 and an N above 998 are refused. The builds
# before this numbering carried x.y.z alone, so every release candidate of
# 0.1.1 was 0.1.1, which is below every version from v0.1.1-rc.19 on.
#
# release.WindowsInstallerVersion, in release/windows.go, is the same; its
# tests run this one too.
function ConvertTo-InstallerVersion([string]$Version) {
    $m = [regex]::Match($Version, '\Av?([0-9]{1,6})\.([0-9]{1,6})\.([0-9]{1,6})(?:-rc\.?([0-9]{1,6}))?(?:-[0-9]{1,6}-g[0-9a-f]{4,40}(?:-dirty)?)?\z')
    if (-not $m.Success) { throw "the version `"$Version`" is not one such as v1.2.3 or v1.2.3-rc.4" }
    $major = [int]$m.Groups[1].Value
    $minor = [int]$m.Groups[2].Value
    $patch = [int]$m.Groups[3].Value
    if ($major -gt 255 -or $minor -gt 255) {
        throw "the version `"$Version`" does not fit an MSI: its first two numbers must be below 256"
    }
    if ($patch -gt 64) { throw "the version `"$Version`" does not fit an MSI: its third number must be at most 64" }
    if (-not $m.Groups[4].Success) {
        $rc = 999
    } else {
        $rc = [int]$m.Groups[4].Value
        if ($rc -lt 1 -or $rc -gt 998) {
            throw "the version `"$Version`" does not fit an MSI: its release candidate must be from 1 to 998"
        }
    }
    '{0}.{1}.{2}' -f $major, $minor, ($patch * 1000 + $rc)
}
