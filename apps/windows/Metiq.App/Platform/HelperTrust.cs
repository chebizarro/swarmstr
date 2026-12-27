using System.Runtime.InteropServices;
using System.Runtime.Versioning;
using System.Security;
using System.Security.AccessControl;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Security.Principal;
using System.Text.Json;
using Metiq.Core.Release;

namespace Metiq.App;

[SupportedOSPlatform("windows")]
internal static class HelperTrust
{
    internal static string Profile => Environment.GetFolderPath(Environment.SpecialFolder.UserProfile);
    internal static string LauncherDirectory => DevelopmentMode
        ? Path.Combine(Profile, "AppData", "Local", "Metiq", "Helpers")
        : Path.Combine(Profile, ".local", "bin");
    private static readonly Guid VerifyV2 = new("00AAC56B-CD44-11D0-8CC2-00C04FC295EE");

    internal static bool DevelopmentMode { get; } =
#if DEBUG
        Environment.GetEnvironmentVariable("METIQ_DEV_UNSIGNED_HELPERS") == "1";
#else
        false;
#endif
    internal static string WindowTitle => DevelopmentMode ? "Metiq — Development (Unsigned Helpers)" : "Metiq";

    // Resolve the pair once. Launching the stable dispatcher after verifying
    // active would re-read the pointer and could run a different generation.
    internal static string? ActiveDirectory()
    {
        if (DevelopmentMode) return LauncherDirectory;
        var root = Path.Combine(Profile, ".local", ".metiq-install");
        var pointer = Path.Combine(root, "active");
        try
        {
            using var identity = WindowsIdentity.GetCurrent();
            if (identity.User is not { } owner || !PathTrusted(pointer, Profile, owner)) return null;
            using var stream = File.Open(pointer, FileMode.Open, FileAccess.Read, FileShare.Read);
            if (!AclTrusted(stream.GetAccessControl(), owner) || stream.Length is < 5 or > 32) return null;
            var bytes = new byte[(int)stream.Length];
            stream.ReadExactly(bytes);
            var generation = System.Text.Encoding.ASCII.GetString(bytes);
            return generation.StartsWith("gen-", StringComparison.Ordinal) &&
                generation.AsSpan(4).IndexOfAnyExceptInRange('0', '9') < 0 ? Path.Combine(root, generation) : null;
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException or SecurityException) { return null; }
    }

    internal static bool HasVerifiedPair()
    {
        if (ActiveDirectory() is not { } dir) return false;
        using var cli = OpenVerified(Path.Combine(dir, "metiq.exe"));
        using var daemon = OpenVerified(Path.Combine(dir, "metiqd.exe"));
        return cli is not null && daemon is not null;
    }

    internal static async Task<bool> EnsurePairAsync(Func<bool> verify, Func<Task<bool>>? install,
        Action installing, CancellationToken cancel)
    {
        if (await Task.Run(verify, cancel)) return true;
        cancel.ThrowIfCancellationRequested();
        if (install is null) return false;
        installing();
        _ = await Task.Run(install, cancel);
        cancel.ThrowIfCancellationRequested();
        return await Task.Run(verify, cancel);
    }

    internal static async Task<bool> InstallPackagedPairAsync()
    {
        if (DevelopmentMode) return false;
        try
        {
            // The package identity supplies a protected WindowsApps location.
            // An unpackaged or unsigned development build cannot bootstrap.
            uint length = 0;
            if (GetCurrentPackagePath(ref length, null) != 122 || length is 0 or > 32768) return false;
            var packagePath = new char[length];
            if (GetCurrentPackagePath(ref length, packagePath) != 0 || length < 2) return false;
            var root = new string(packagePath, 0, (int)length - 1);
            var helper = Path.Combine(root, "helpers", "metiq.exe");
            using var held = File.Open(helper, FileMode.Open, FileAccess.Read, FileShare.Read);
            if (!ReleaseSignerMatches(held, ReleaseManifest.PinnedWindowsSigners())) return false;
            var start = new System.Diagnostics.ProcessStartInfo(helper)
            {
                UseShellExecute = false, CreateNoWindow = true, WorkingDirectory = root
            };
            start.Environment["USERPROFILE"] = Profile;
            start.Environment["PATH"] = Environment.SystemDirectory;
            start.ArgumentList.Add("desktop-install-helpers");
            using var child = System.Diagnostics.Process.Start(start);
            if (child is null) return false;
            // The transactional install must reach its own completion barrier.
            await child.WaitForExitAsync().ConfigureAwait(false);
            return child.ExitCode == 0;
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException or SecurityException or
            System.ComponentModel.Win32Exception or COMException or InvalidOperationException or JsonException or
            CryptographicException or ArgumentException or KeyNotFoundException) { return false; }
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true)]
    private static extern int GetCurrentPackagePath(ref uint pathLength, [Out] char[]? path);

    // Trust a pinned signer from WinVerifyTrust's verified chain, not an
    // arbitrary certificate in the file or the signer of the running process.
    internal static IDisposable? OpenVerified(string path)
    {
        FileStream? file = null;
        try
        {
            using var identity = WindowsIdentity.GetCurrent();
            if (Path.GetFileName(path) is not ("metiq.exe" or "metiqd.exe") ||
                identity.User is not { } owner || !PathTrusted(path, Profile, owner)) return null;
            file = File.Open(path, FileMode.Open, FileAccess.Read, FileShare.Read);
            if (!AclTrusted(file.GetAccessControl(), owner)) return null;
            if (!DevelopmentMode && !ReleaseSignerMatches(file, ReleaseManifest.PinnedWindowsSigners())) return null;
            var held = file;
            file = null;
            return held; // Deny writes/deletion of the exact verified file through process completion.
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException or SecurityException or CryptographicException or ArgumentException or JsonException or InvalidOperationException or KeyNotFoundException)
        {
            return null;
        }
        finally { file?.Dispose(); }
    }

    internal static bool PathTrusted(string file, string profile, SecurityIdentifier owner)
    {
        if (!Path.IsPathFullyQualified(file) || !Path.IsPathFullyQualified(profile) ||
            file != Path.GetFullPath(file) || file.Length < 4 || file[1] != ':' || file[2] != '\\' ||
            file.AsSpan(3).Contains(':') || !file.StartsWith(profile + "\\", StringComparison.OrdinalIgnoreCase) ||
            (File.GetAttributes(file) & (FileAttributes.ReparsePoint | FileAttributes.Directory | FileAttributes.Device)) != 0)
            return false;
        for (var directory = Path.GetDirectoryName(file); directory is not null; directory = Path.GetDirectoryName(directory))
        {
            if ((File.GetAttributes(directory) & (FileAttributes.ReparsePoint | FileAttributes.Directory)) != FileAttributes.Directory)
                return false;
            bool aboveProfile = directory.Length < profile.Length;
            if (!AclTrusted(new DirectoryInfo(directory).GetAccessControl(), owner, aboveProfile)) return false;
        }
        return true;
    }

    internal static bool AclTrusted(FileSystemSecurity security, SecurityIdentifier owner, bool ancestor = false)
    {
        // Above the profile, creating a sibling (e.g. at the drive root) is not
        // authority to replace the verified path. Delete-child or ACL changes are.
        const int replace = (int)(FileSystemRights.Delete | FileSystemRights.DeleteSubdirectoriesAndFiles | FileSystemRights.ChangePermissions |
            FileSystemRights.TakeOwnership) | 0x10000000; // GENERIC_ALL
        const int write = replace | (int)FileSystemRights.Write | 0x40000000; // GENERIC_WRITE
        bool Trusted(SecurityIdentifier sid) => sid.IsWellKnown(WellKnownSidType.LocalSystemSid) ||
            sid.IsWellKnown(WellKnownSidType.BuiltinAdministratorsSid) ||
            sid.Value == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" || // TrustedInstaller
            (!ancestor && sid.Equals(owner));
        var descriptor = new RawSecurityDescriptor(security.GetSecurityDescriptorBinaryForm(), 0);
        if (descriptor.Owner is null || !Trusted(descriptor.Owner) || descriptor.DiscretionaryAcl is null) return false;
        foreach (GenericAce ace in descriptor.DiscretionaryAcl)
        {
            if ((ace.AceFlags & AceFlags.InheritOnly) != 0) continue;
            if (ace is not QualifiedAce qualified) return false;
            if (qualified.AceQualifier == AceQualifier.AccessAllowed && !Trusted(qualified.SecurityIdentifier) &&
                (qualified.AccessMask & (ancestor ? replace : write)) != 0) return false;
        }
        return true;
    }

    internal static bool ReleaseSignerMatches(FileStream file, IReadOnlyCollection<string> pins) =>
        pins.Count > 0 && TrustedSigner(file) is { } signer && pins.Contains(signer, StringComparer.OrdinalIgnoreCase);

    internal static string? TrustedSigner(FileStream file)
    {
        var data = new WinTrustData
        {
            Size = (uint)Marshal.SizeOf<WinTrustData>(), UIChoice = 2, RevocationChecks = 1, UnionChoice = 1,
            StateAction = 1, ProviderFlags = 0x80, // WTD_REVOCATION_CHECK_CHAIN_EXCLUDE_ROOT
        };
        var action = VerifyV2;
        var info = Marshal.AllocHGlobal(Marshal.SizeOf<WinTrustFile>());
        var path = Marshal.StringToHGlobalUni(file.Name);
        try
        {
            Marshal.StructureToPtr(new WinTrustFile
            {
                Size = (uint)Marshal.SizeOf<WinTrustFile>(), Path = path,
                File = file.SafeFileHandle.DangerousGetHandle()
            }, info, false);
            data.FileInfo = info;
            if (WinVerifyTrust(new IntPtr(-1), ref action, ref data) != 0) return null;
            var provider = WTHelperProvDataFromStateData(data.StateData);
            if (provider == IntPtr.Zero) return null;
            var signer = WTHelperGetProvSignerFromChain(provider, 0, false, 0);
            if (signer == IntPtr.Zero) return null;
            var certificate = WTHelperGetProvCertFromChain(signer, 0);
            if (certificate == IntPtr.Zero) return null;
            var context = Marshal.PtrToStructure<ProviderCertPrefix>(certificate).CertContext;
            if (context == IntPtr.Zero) return null;
            using var cert = new X509Certificate2(context);
            return cert.GetCertHashString(HashAlgorithmName.SHA256);
        }
        finally
        {
            if (data.StateData != IntPtr.Zero)
            {
                data.StateAction = 2;
                WinVerifyTrust(new IntPtr(-1), ref action, ref data);
            }
            Marshal.FreeHGlobal(path);
            Marshal.FreeHGlobal(info);
            GC.KeepAlive(file);
        }
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct WinTrustFile { internal uint Size; internal IntPtr Path, File, KnownSubject; }

    [StructLayout(LayoutKind.Sequential)]
    private struct WinTrustData
    {
        internal uint Size;
        internal IntPtr PolicyCallbackData, ClientData;
        internal uint UIChoice, RevocationChecks, UnionChoice;
        internal IntPtr FileInfo;
        internal uint StateAction;
        internal IntPtr StateData, UrlReference;
        internal uint ProviderFlags, UIContext;
        internal IntPtr SignatureSettings;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct ProviderCertPrefix { internal uint Size; internal IntPtr CertContext; }

    [DllImport("wintrust.dll", ExactSpelling = true)]
    private static extern int WinVerifyTrust(IntPtr hwnd, ref Guid action, ref WinTrustData data);
    [DllImport("wintrust.dll", ExactSpelling = true)]
    private static extern IntPtr WTHelperProvDataFromStateData(IntPtr state);
    [DllImport("wintrust.dll", ExactSpelling = true)]
    private static extern IntPtr WTHelperGetProvSignerFromChain(IntPtr provider, uint index, [MarshalAs(UnmanagedType.Bool)] bool counter, uint counterIndex);
    [DllImport("wintrust.dll", ExactSpelling = true)]
    private static extern IntPtr WTHelperGetProvCertFromChain(IntPtr signer, uint index);
}
