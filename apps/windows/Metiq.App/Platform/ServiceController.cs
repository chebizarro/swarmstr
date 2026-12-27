using System.ComponentModel;
using System.Diagnostics;
using System.Runtime.Versioning;
using System.Text.Json;

namespace Metiq.App;

internal sealed class ServiceController(string helper, Func<string, IDisposable?> verify,
    Action<ProcessStartInfo>? fixtureLauncher = null, Func<string?>? activeDirectory = null)
{
    internal enum Operation { Status, Install, Start, Stop, Restart, Uninstall }
    internal enum Outcome { Observed, Reconciled, LaunchUnconfirmed, NeedsLimitedToken, Unknown, Untrusted, Busy, Cancelled }
    internal sealed record Result(Outcome Outcome, string? State = null)
    {
        internal string Message => Outcome switch
        {
            Outcome.Observed => State!,
            Outcome.Reconciled => $"Action not confirmed; current status: {State}",
            Outcome.LaunchUnconfirmed => $"Start not confirmed; current status: {State}",
            Outcome.NeedsLimitedToken => "This Windows account cannot start a non-elevated daemon. Sign in with a standard account or enable User Account Control (UAC).",
            Outcome.Untrusted => "Could not verify the installed Metiq helper.",
            Outcome.Busy => "Another service action is in progress.",
            Outcome.Cancelled => "Service action cancelled.",
            _ => "Status unknown; check status before trying again."
        };
    }

    [SupportedOSPlatform("windows")]
    internal static ServiceController Local { get; } = new(Path.Combine(HelperTrust.LauncherDirectory, "metiq.exe"),
        HelperTrust.OpenVerified, activeDirectory: HelperTrust.ActiveDirectory);

    private int busy;
    private bool needsStatus;

    internal async Task<Result> CallAsync(Operation op, CancellationToken cancellation = default, bool autostart = false)
    {
        if (!Enum.IsDefined(op)) throw new ArgumentOutOfRangeException(nameof(op));
        if (Interlocked.CompareExchange(ref busy, 1, 0) != 0) return new(Outcome.Busy);
        try
        {
            if (cancellation.IsCancellationRequested) return new(Outcome.Cancelled);
            if (op != Operation.Status && needsStatus) return new(Outcome.Unknown);
            // ACL and Authenticode verification may block; never do it on the UI dispatcher.
            var result = await Task.Run(() => InvokeAsync(op, cancellation, autostart)).ConfigureAwait(false);
            bool ambiguous = result.Outcome == Outcome.Unknown || (result.State is not null && cancellation.IsCancellationRequested);
            bool confirmStart = result.State is not null && op is (Operation.Start or Operation.Restart);
            if (op != Operation.Status && (ambiguous || confirmStart))
            {
                // Task Scheduler accepting Run is not proof that the interactive worker launched.
                // A rejected/missing receipt can also follow a completed mutation. Do not repeat it.
                var status = await Task.Run(() => InvokeAsync(Operation.Status, CancellationToken.None)).ConfigureAwait(false);
                result = status.State is null ? new(Outcome.Unknown) : ambiguous ? new(Outcome.Reconciled, status.State)
                    : status.State == "running" ? status : new(Outcome.LaunchUnconfirmed, status.State);
            }
            if (result.State is not null) needsStatus = false;
            else if (result.Outcome == Outcome.Unknown) needsStatus = true;
            return result;
        }
        finally { Volatile.Write(ref busy, 0); }
    }

    private static ProcessStartInfo StartInfo(string helper, string stableDaemon, Operation op, bool autostart)
    {
        var dir = Path.GetDirectoryName(helper)!;
        var info = new ProcessStartInfo(helper)
        {
            WorkingDirectory = dir, UseShellExecute = false, CreateNoWindow = true,
            RedirectStandardOutput = true, RedirectStandardError = true, RedirectStandardInput = true
        };
        info.Environment["PATH"] = Environment.SystemDirectory;
        info.Environment["USERPROFILE"] = Environment.GetFolderPath(Environment.SpecialFolder.UserProfile);
        foreach (var argument in new[] { "daemon", "--user-task", "--json", op.ToString().ToLowerInvariant() })
            info.ArgumentList.Add(argument);
        if (op == Operation.Install)
        {
            info.ArgumentList.Add("--bin");
            info.ArgumentList.Add(stableDaemon);
            if (autostart) info.ArgumentList.Add("--autostart");
        }
        return info;
    }

    private async Task<Result> InvokeAsync(Operation op, CancellationToken cancellation, bool autostart = false)
    {
        var dir = activeDirectory is null ? Path.GetDirectoryName(helper)! : activeDirectory();
        if (dir is null) return new(Outcome.Untrusted);
        var executable = activeDirectory is null ? helper : Path.Combine(dir, "metiq.exe");
        var stableDaemon = Path.Combine(Path.GetDirectoryName(helper)!, "metiqd.exe");
        using var cli = verify(executable);
        if (cli is null) return new(Outcome.Untrusted);
        using var daemon = op == Operation.Install ? verify(Path.Combine(dir, "metiqd.exe")) : null;
        using var launcher = op == Operation.Install && dir != Path.GetDirectoryName(stableDaemon) ? verify(stableDaemon) : null;
        if (op == Operation.Install && (daemon is null || (dir != Path.GetDirectoryName(stableDaemon) && launcher is null)))
            return new(Outcome.Untrusted);
        if (cancellation.IsCancellationRequested) return new(Outcome.Cancelled);
        var start = StartInfo(executable, stableDaemon, op, autostart);
        fixtureLauncher?.Invoke(start);
        using var child = new Process { StartInfo = start };
        try
        {
            if (!child.Start()) return new(Outcome.Unknown);
            // Process exit is the completion signal; the watchdog only bounds failure.
            using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(70));
            child.StandardInput.Close();
            var output = child.StandardOutput.ReadToEndAsync(deadline.Token);
            var errors = child.StandardError.BaseStream.CopyToAsync(Stream.Null, deadline.Token);
            try
            {
                await child.WaitForExitAsync(deadline.Token).ConfigureAwait(false);
                await Task.WhenAll(output, errors).ConfigureAwait(false);
            }
            catch (OperationCanceledException) when (deadline.IsCancellationRequested)
            {
                try { child.Kill(entireProcessTree: true); }
                catch (Exception error) when (error is Win32Exception or InvalidOperationException) { }
                await child.WaitForExitAsync().ConfigureAwait(false);
                return new(Outcome.Unknown);
            }
            var json = await output.ConfigureAwait(false);
            if (json.Length > 65536) return new(Outcome.Unknown);
            using var doc = JsonDocument.Parse(json);
            var value = doc.RootElement;
            if (value.ValueKind != JsonValueKind.Object ||
                !value.TryGetProperty("schema_version", out var version) || version.ValueKind != JsonValueKind.Number ||
                !version.TryGetInt32(out var schema) || schema != 1 ||
                Text(value, "operation") != op.ToString().ToLowerInvariant() || Text(value, "mode") != "user-task" ||
                !value.TryGetProperty("ok", out var ok)) return new(Outcome.Unknown);
            if (child.ExitCode != 0)
            {
                // This refusal is emitted before a mutation. Do not reconcile it into a generic status.
                return (op is Operation.Start or Operation.Restart) && ok.ValueKind == JsonValueKind.False &&
                    Text(value, "error_code") == "user-task-needs-limited-token" ? new(Outcome.NeedsLimitedToken) : new(Outcome.Unknown);
            }
            if (ok.ValueKind == JsonValueKind.True && !value.TryGetProperty("error", out _) && !value.TryGetProperty("error_code", out _) &&
                value.TryGetProperty("status", out var status) && status.ValueKind == JsonValueKind.Object &&
                Text(status, "state") is ("not-installed" or "stopped" or "starting" or "running" or "failed" or "stopping") and var state)
                return new(Outcome.Observed, state);
        }
        catch (Exception error) when (error is Win32Exception or IOException or JsonException or InvalidOperationException) { }
        return new(Outcome.Unknown);
    }

    private static string? Text(JsonElement value, string key) =>
        value.TryGetProperty(key, out var text) && text.ValueKind == JsonValueKind.String ? text.GetString() : null;
}
