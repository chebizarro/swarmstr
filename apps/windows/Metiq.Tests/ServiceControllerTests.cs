using System.Security.AccessControl;
using System.Security.Principal;
using System.Runtime.Versioning;
using Metiq.App;
using Xunit;
using static Metiq.App.ServiceController;

namespace Metiq.Tests;

[SupportedOSPlatform("windows")]
public sealed class ServiceControllerTests
{
    [Fact]
    public async Task MissingPairShowsInstallingAndMustVerifyAfterStaging()
    {
        List<string> events = [];
        Assert.False(await HelperTrust.EnsurePairAsync(() => { events.Add("verify"); return false; },
            () => { events.Add("stage"); return Task.FromResult(true); },
            () => events.Add("installing"), CancellationToken.None));
        Assert.Equal(["verify", "installing", "stage", "verify"], events);
    }

    [Fact]
    public async Task OperationsConfirmWindowsLaunchSeparately()
    {
        if (!OperatingSystem.IsWindows()) return;
        using var f = new Fixture();
        Assert.Equal(new Result(Outcome.Observed, "stopped"), await f.Controller.CallAsync(Operation.Status));
        Assert.Equal(new Result(Outcome.Observed, "stopped"), await f.Controller.CallAsync(Operation.Install));
        Assert.Equal(new Result(Outcome.Observed, "running"), await f.Controller.CallAsync(Operation.Start));
        Assert.Equal(new Result(Outcome.Observed, "stopped"), await f.Controller.CallAsync(Operation.Stop));
        Assert.Equal(new Result(Outcome.Observed, "running"), await f.Controller.CallAsync(Operation.Restart));
        Assert.Equal(new Result(Outcome.Observed, "not-installed"), await f.Controller.CallAsync(Operation.Uninstall));
        f.Mode("no-launch");
        Assert.Equal(new Result(Outcome.LaunchUnconfirmed, "stopped"), await f.Controller.CallAsync(Operation.Start));
        Assert.Equal(["status", "install", "start", "status", "stop", "restart", "status", "uninstall", "start", "status"], f.Calls());
    }

    [Fact]
    public async Task LimitedTokenRefusalRemainsActionableWithoutReconciliation()
    {
        if (!OperatingSystem.IsWindows()) return;
        using var f = new Fixture();
        f.Mode("limited-token-refusal");
        var result = await f.Controller.CallAsync(Operation.Start);
        Assert.Equal(new Result(Outcome.NeedsLimitedToken), result);
        Assert.Contains("standard account", result.Message);
        Assert.DoesNotContain("private fixture diagnostic", result.Message);
        Assert.Equal(["start"], f.Calls());
    }

    [Fact]
    public async Task UnknownOutcomeChecksStatusWithoutReplayingAndFencesFurtherMutations()
    {
        if (!OperatingSystem.IsWindows()) return;
        using var f = new Fixture();
        f.Mode("malformed");
        Assert.Equal(new Result(Outcome.Reconciled, "stopped"), await f.Controller.CallAsync(Operation.Start));
        f.Mode("crash");
        Assert.Equal(new Result(Outcome.Reconciled, "stopped"), await f.Controller.CallAsync(Operation.Restart));
        f.Mode("all");
        Assert.Equal(new Result(Outcome.Unknown), await f.Controller.CallAsync(Operation.Stop));
        Assert.Equal(new Result(Outcome.Unknown), await f.Controller.CallAsync(Operation.Install));
        f.Mode("");
        Assert.Equal(new Result(Outcome.Observed, "stopped"), await f.Controller.CallAsync(Operation.Status));
        Assert.Equal(["start", "status", "restart", "status", "stop", "status", "status"], f.Calls());
    }

    [Fact]
    public async Task SecondMutationCannotDispatchAndCancellationIsReconciled()
    {
        if (!OperatingSystem.IsWindows()) return;
        using var f = new Fixture();
        f.Mode("block");
        using var cancellation = new CancellationTokenSource();
        var first = f.Controller.CallAsync(Operation.Stop, cancellation.Token);
        try
        {
            Assert.True(await Task.Run(() => f.Entered.WaitOne(TimeSpan.FromSeconds(20))));
            Assert.Equal(new Result(Outcome.Busy), await f.Controller.CallAsync(Operation.Uninstall));
            cancellation.Cancel();
        }
        finally { f.Release.Set(); }
        Assert.Equal(new Result(Outcome.Reconciled, "stopped"), await first);
        Assert.Equal(["stop", "status"], f.Calls());
    }

    [Fact]
    public async Task UnsignedHelperAndUnsafeAclNeverDispatch()
    {
        if (!OperatingSystem.IsWindows()) return;
        using var f = new Fixture();
        using (var unsigned = File.OpenRead(f.Helper))
        {
            Assert.Null(HelperTrust.TrustedSigner(unsigned));
            Assert.False(HelperTrust.ReleaseSignerMatches(unsigned, [new string('a', 64)]));
        }
        var verified = new ServiceController(f.Helper, HelperTrust.OpenVerified);
        Assert.Equal(new Result(Outcome.Untrusted), await verified.CallAsync(Operation.Status));
        using var identity = WindowsIdentity.GetCurrent();
        Assert.True(HelperTrust.PathTrusted(f.Helper, HelperTrust.Profile, identity.User!));
        var dir = new DirectoryInfo(Path.GetDirectoryName(f.Helper)!);
        var acl = dir.GetAccessControl();
        Assert.True(HelperTrust.AclTrusted(acl, identity.User!));
        acl.AddAccessRule(new FileSystemAccessRule(new SecurityIdentifier(WellKnownSidType.WorldSid, null),
            FileSystemRights.Write, AccessControlType.Allow));
        dir.SetAccessControl(acl);
        Assert.False(HelperTrust.PathTrusted(f.Helper, HelperTrust.Profile, identity.User!));
        Assert.Empty(f.Calls());
    }

    [Fact]
    public void AuthenticodeRejectsUnpinnedSignerAndTamperedSignedBytes()
    {
        if (!OperatingSystem.IsWindows()) return;
        // Use the official SDK's embedded-signed host as a fixture, not a system
        // catalog signature. Read its cert independently; don't change root trust.
        var runtime = System.Runtime.InteropServices.RuntimeEnvironment.GetRuntimeDirectory();
        var source = Path.GetFullPath(Path.Combine(runtime, "..", "..", "..", "dotnet.exe"));
        using var cert = System.Security.Cryptography.X509Certificates.X509Certificate.CreateFromSignedFile(source);
        var pin = Convert.ToHexString(System.Security.Cryptography.SHA256.HashData(cert.GetRawCertData()));
        using var fixture = new Fixture();
        File.Copy(source, fixture.Helper, overwrite: true);
        using (var signed = File.OpenRead(fixture.Helper))
        {
            Assert.True(HelperTrust.ReleaseSignerMatches(signed, [pin]));
            Assert.False(HelperTrust.ReleaseSignerMatches(signed, [new string('0', 64)]));
        }
        using (var edit = File.Open(fixture.Helper, FileMode.Open, FileAccess.ReadWrite))
        {
            using var pe = new System.Reflection.PortableExecutable.PEReader(edit,
                System.Reflection.PortableExecutable.PEStreamOptions.LeaveOpen);
            var text = pe.PEHeaders.SectionHeaders.First(section => section.Name == ".text");
            Assert.True(text.SizeOfRawData > 0);
            edit.Position = text.PointerToRawData;
            int original = edit.ReadByte();
            Assert.InRange(original, 0, 255);
            edit.Position = text.PointerToRawData;
            edit.WriteByte((byte)(original ^ 1));
        }
        using var tampered = File.OpenRead(fixture.Helper);
        Assert.False(HelperTrust.ReleaseSignerMatches(tampered, [pin]));
    }

    private sealed class Fixture : IDisposable
    {
        private readonly string name = "MetiqW81-" + Guid.NewGuid().ToString("N");
        private readonly string directory;
        internal EventWaitHandle Entered { get; }
        internal EventWaitHandle Release { get; }
        internal ServiceController Controller { get; }
        internal string Helper => Path.Combine(directory, "metiq.exe");

        internal Fixture()
        {
            directory = Path.Combine(HelperTrust.Profile, name);
            Directory.CreateDirectory(directory);
            File.WriteAllText(Helper, "unsigned fixture");
            File.WriteAllText(Path.Combine(directory, "metiqd.exe"), "fixture");
            File.WriteAllText(Path.Combine(directory, "calls"), "");
            File.WriteAllText(Path.Combine(directory, "state"), "stopped");
            Mode("");
            var script = Path.Combine(directory, "fixture.ps1");
            File.WriteAllText(script, """
                $ErrorActionPreference = 'Stop'
                if (($args[0..2] -join ' ') -cne 'daemon --user-task --json') { exit 10 }
                $op = $args[3]
                if ($op -ceq 'install' -and ($args[4] -cne '--bin' -or $args[5] -ne "$pwd\metiqd.exe")) { exit 11 }
                Add-Content calls $op
                $mode = [IO.File]::ReadAllText("$pwd\mode")
                if ($mode -eq 'block' -and $op -ne 'status') {
                    $entered = [Threading.EventWaitHandle]::OpenExisting($env:METIQ_FIXTURE + '-entered')
                    $release = [Threading.EventWaitHandle]::OpenExisting($env:METIQ_FIXTURE + '-release')
                    $null = $entered.Set()
                    if (-not $release.WaitOne(30000)) { exit 12 }
                }
                if ($mode -eq 'all' -or ($mode -eq 'malformed' -and $op -ne 'status')) { 'malformed'; exit 0 }
                if ($mode -eq 'crash' -and $op -ne 'status') { Stop-Process -Id $PID -Force; exit 13 }
                if ($mode -eq 'limited-token-refusal' -and $op -eq 'start') {
                    '{"schema_version":1,"operation":"start","mode":"user-task","ok":false,"error_code":"user-task-needs-limited-token","error":"private fixture diagnostic"}'
                    exit 1
                }
                $state = [IO.File]::ReadAllText("$pwd\state")
                if ($op -in 'start','restart') {
                    $state = 'running'
                    if ($mode -ne 'no-launch') { [IO.File]::WriteAllText("$pwd\state", $state) }
                }
                if ($op -in 'install','stop') {
                    $state = 'stopped'
                    [IO.File]::WriteAllText("$pwd\state", $state)
                }
                if ($op -eq 'uninstall') { $state = 'not-installed'; [IO.File]::WriteAllText("$pwd\state", 'stopped') }
                @{schema_version=1; mode='user-task'; operation=$op; ok=$true; status=@{state=$state}} | ConvertTo-Json -Compress
                """);
            Entered = new EventWaitHandle(false, EventResetMode.ManualReset, name + "-entered");
            Release = new EventWaitHandle(false, EventResetMode.ManualReset, name + "-release");
            Controller = new ServiceController(Helper, File.OpenRead, start =>
            {
                start.FileName = Path.Combine(Environment.SystemDirectory, "WindowsPowerShell", "v1.0", "powershell.exe");
                int index = 0;
                foreach (var arg in new[] { "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script })
                    start.ArgumentList.Insert(index++, arg);
                start.Environment["METIQ_FIXTURE"] = name;
            });
        }

        internal void Mode(string mode) => File.WriteAllText(Path.Combine(directory, "mode"), mode);
        internal string[] Calls() => File.ReadAllLines(Path.Combine(directory, "calls"));
        public void Dispose()
        {
            Entered.Dispose();
            Release.Dispose();
            Directory.Delete(directory, recursive: true);
        }
    }
}
