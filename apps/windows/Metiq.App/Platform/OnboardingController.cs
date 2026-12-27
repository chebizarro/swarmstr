using System.Diagnostics;
using System.Security.Cryptography;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class OnboardingController(DesktopApp app, CancellationToken lifetime) : IDisposable
{
    private Process? helper;
    private readonly CancellationTokenSource cancel = CancellationTokenSource.CreateLinkedTokenSource(lifetime);
    private string phase = "welcome", endpoint = "", binding = "";
    private NativeProfile? saved;
    private string? recovery, notice;
    private bool busy, manual, autostart;
    private Task? operation;
    private readonly ContentControl frame = new();
    private readonly ContentDialog dialog = new() { Title = "Set Up Metiq", CloseButtonText = "Later" };
    private sealed record Reply(string Phase, string? Endpoint, string? Binding, string? RecoveryKey, string? DeviceToken, string? Code);
    private static readonly JsonSerializerOptions Json = new(JsonSerializerDefaults.Web);

    internal async Task<(bool Manual, NativeProfile? Profile, string Endpoint)> ShowAsync(XamlRoot root)
    {
        dialog.XamlRoot = root;
        dialog.Content = frame;
        dialog.Closing += (_, _) => { cancel.Cancel(); ClosePipe(); };
        using var registration = lifetime.Register(() => frame.DispatcherQueue.TryEnqueue(dialog.Hide));
        Render();
        await dialog.ShowAsync();
        if (operation is not null) await operation;
        if (helper is not null) await helper.WaitForExitAsync();
        return (manual, saved, endpoint);
    }

    private void ClosePipe()
    {
        try { helper?.StandardInput.BaseStream.Close(); }
        catch (Exception e) when (e is IOException or InvalidOperationException) { }
    }

    public void Dispose()
    {
        cancel.Cancel();
        ClosePipe();
        helper?.Dispose();
        cancel.Dispose();
    }

    private async Task LaunchAsync()
    {
        helper = await Task.Run(() =>
        {
            var dir = HelperTrust.ActiveDirectory() ?? throw new InvalidOperationException("Helpers not installed.");
            var cli = Path.Combine(dir, "metiq.exe");
            using var trusted = HelperTrust.OpenVerified(cli);
            using var daemon = HelperTrust.OpenVerified(Path.Combine(dir, "metiqd.exe"));
            if (trusted is null || daemon is null) throw new InvalidOperationException("Helpers not verified.");
            var start = new ProcessStartInfo(cli)
            {
                UseShellExecute = false, CreateNoWindow = true, WorkingDirectory = dir,
                RedirectStandardInput = true, RedirectStandardOutput = true, RedirectStandardError = true
            };
            start.Environment["USERPROFILE"] = HelperTrust.Profile;
            start.Environment["PATH"] = Environment.SystemDirectory;
            start.ArgumentList.Add("desktop-onboard");
            start.ArgumentList.Add(app.OnboardingMetadata);
            return Process.Start(start) ?? throw new InvalidOperationException("Helper did not launch.");
        }, cancel.Token);
        if (cancel.IsCancellationRequested) { ClosePipe(); cancel.Token.ThrowIfCancellationRequested(); }
        _ = helper.StandardError.BaseStream.CopyToAsync(Stream.Null);
    }

    private async Task<Reply> AskAsync(string action, object? parameters = null, byte[]? seed = null, string? token = null,
        bool serviceRunning = false)
    {
        var process = helper ?? throw new InvalidOperationException();
        var cancellation = cancel.Token;
        var request = JsonSerializer.SerializeToUtf8Bytes(new { action, @params = parameters, seed, deviceToken = token, serviceRunning });
        try
        {
            var pipe = process.StandardInput.BaseStream;
            await pipe.WriteAsync(request, cancellation);
            await pipe.WriteAsync(new byte[] { 10 }, cancellation);
            await pipe.FlushAsync(cancellation);
        }
        finally { CryptographicOperations.ZeroMemory(request); }
        var line = await process.StandardOutput.ReadLineAsync(cancellation);
        if (line is null || line.Length > 65536) throw new IOException("Helper disconnected.");
        return JsonSerializer.Deserialize<Reply>(line, Json) ?? throw new IOException("Helper response invalid.");
    }

    private void Apply(Reply reply)
    {
        phase = reply.Phase;
        endpoint = reply.Endpoint ?? endpoint;
        binding = reply.Binding ?? binding;
        recovery = reply.RecoveryKey;
        if (reply.Code is not null)
            notice = phase == "pairing" ? "Setup is committed. The gateway is not ready; resolve the startup issue and retry pairing." :
                "The step was not confirmed. Check your inputs or reopen setup to resume.";
    }

    private NativeProfile Proposed()
    {
        if (!Guid.TryParseExact(binding, "D", out _)) throw new IOException("Invalid binding.");
        var profile = new NativeProfile(1, binding, "local", endpoint, binding);
        _ = profile.GatewayUri();
        return profile;
    }

    private async Task PairAsync()
    {
        var profile = Proposed();
        var current = app.OnboardingVault.Read(profile, "operator");
        byte[] seed;
        if (current is null) _ = DeviceIdentity.Create(out seed);
        else seed = current.Seed;
        try
        {
            var token = current?.Token;
            if (token is null)
            {
                var reply = await AskAsync("pair", seed: seed);
                if (reply.Code is not null || reply.DeviceToken is null) { Apply(reply); return; }
                token = reply.DeviceToken;
                app.OnboardingVault.WriteNew(profile, "operator", new Credential(seed, token));
            }
            bool running = current is not null && (await ServiceController.Local.CallAsync(ServiceController.Operation.Status, cancel.Token)).State == "running";
            var confirmation = await AskAsync("confirm", seed: seed, token: token, serviceRunning: running);
            if (confirmation.Code is null && confirmation.Phase == "service") app.Profiles.Save(profile);
            Apply(confirmation);
        }
        finally { CryptographicOperations.ZeroMemory(seed); }
    }

    private async Task ServiceAsync()
    {
        var profile = Proposed();
        var credential = app.OnboardingVault.Read(profile, "operator") ?? throw new IOException("Pairing missing.");
        try
        {
            if ((await AskAsync("release")).Code is not null) throw new IOException("Handoff not released.");
            var service = ServiceController.Local;
            var state = (await service.CallAsync(ServiceController.Operation.Status, cancel.Token)).State;
            if (state is null) throw new IOException("Unknown supervisor status.");
            if (state == "not-installed")
                state = (await service.CallAsync(ServiceController.Operation.Install, cancel.Token, autostart)).State
                    ?? throw new IOException("Registration unconfirmed.");
            cancel.Token.ThrowIfCancellationRequested();
            if (state != "running")
            {
                var start = await service.CallAsync(ServiceController.Operation.Start, cancel.Token);
                if (start.Outcome == ServiceController.Outcome.NeedsLimitedToken)
                {
                    notice = "Setup is committed. " + start.Message;
                    return;
                }
            }
            if ((await service.CallAsync(ServiceController.Operation.Status, cancel.Token)).State != "running")
                throw new IOException("Service launch not confirmed.");
            var reply = await AskAsync("authenticate", seed: credential.Seed, token: credential.Token, serviceRunning: true);
            if (reply.Code is not null || reply.Phase != "ready" || (await service.CallAsync(ServiceController.Operation.Status, cancel.Token)).State != "running")
                throw new IOException("Service authentication failed.");
            await app.Storage(profile).RecordManagedServiceAsync("user-task");
            saved = profile;
            Apply(reply);
        }
        finally { CryptographicOperations.ZeroMemory(credential.Seed); }
    }

    private async Task RunAsync(Func<Task> action)
    {
        if (busy || cancel.IsCancellationRequested) return;
        busy = true;
        notice = null;
        Render();
        try { await action(); }
        catch (Exception) when (cancel.IsCancellationRequested) { }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or InvalidOperationException or JsonException
            or System.ComponentModel.Win32Exception or CryptographicException or GatewayException)
        {
            if (phase != "service") phase = "recoverableFailure";
            notice = phase == "service" ? "Setup is committed. Retry service setup to reconcile its current status." : "Setup could not proceed. Check the verified helpers and local daemon.";
        }
        finally { busy = false; if (!cancel.IsCancellationRequested) Render(); }
    }

    private void Render()
    {
        var page = new StackPanel { Spacing = ShellStyle.SectionSpacing };
        dialog.CloseButtonText = phase == "ready" ? "Close" : busy ? "Cancel" : "Later";
        frame.Content = new ScrollViewer { Content = page, MaxHeight = 520 };
        void Text(string value) => page.Children.Add(new TextBlock { Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true });
        void Button(string label, Func<Task> action, bool enabled = true, bool primary = true)
        {
            var button = new Button { Content = new TextBlock { Text = label, TextWrapping = TextWrapping.Wrap }, IsEnabled = enabled };
            Microsoft.UI.Xaml.Automation.AutomationProperties.SetName(button, label);
            if (primary) ShellStyle.Primary(button);
            button.Click += async (_, _) => await (operation = RunAsync(action));
            page.Children.Add(button);
        }
        void Manual(string label) => Button(label, () => { manual = true; dialog.Hide(); return Task.CompletedTask; }, primary: phase == "existing");
        if (recovery is not null) Text("Back up this private key now. It will not be shown again.\n" + recovery);
        var heading = phase switch
        {
            "discovering" => "Checking This Computer",
            "installing" => "Installing Verified Helpers",
            "identity" => "1 of 6 · Identity",
            "configuration" => "2 of 6 · Configuration",
            "verifying" => "3 of 6 · Provider Check",
            "activating" => "4 of 6 · Activation",
            "pairing" => "5 of 6 · Pairing",
            "service" => "6 of 6 · Service",
            "ready" => "Setup Complete",
            _ => "Welcome"
        };
        page.Children.Add(ShellStyle.Heading(heading, page: true));
        if (notice is not null)
            page.Children.Add(new InfoBar { IsOpen = true, IsClosable = false, Severity = InfoBarSeverity.Error, Message = notice });
        if (busy)
        {
            var progress = new ProgressRing { IsActive = true };
            Microsoft.UI.Xaml.Automation.AutomationProperties.SetName(progress, "Working");
            page.Children.Add(progress);
            return;
        }
        switch (phase)
        {
            case "welcome":
            case "recoverableFailure":
                Button(phase == "welcome" ? "Set Up This Computer" : "Resume Setup", async () =>
                {
                    phase = "discovering";
                    Render();
                    ClosePipe();
                    if (helper is not null)
                    {
                        await helper.WaitForExitAsync(cancel.Token);
                        helper.Dispose(); helper = null;
                    }
                    if (!await HelperTrust.EnsurePairAsync(HelperTrust.HasVerifiedPair,
                        HelperTrust.DevelopmentMode ? null : HelperTrust.InstallPackagedPairAsync,
                        () => { phase = "installing"; Render(); }, cancel.Token))
                        throw new InvalidOperationException("Helpers not verified.");
                    await LaunchAsync(); Apply(await AskAsync("discover"));
                });
                Manual("Connect to a Daemon"); break;
            case "existing":
                Text("An existing daemon was detected. Its configuration and service have not been changed.");
                Manual("Connect to a Daemon"); break;
            case "identity":
                var mode = new ComboBox { Header = "Identity", ItemsSource = new[] { "Generate a key", "Import a private key", "Use a remote signer" }, SelectedIndex = 0 };
                var material = new PasswordBox { Header = "Private key or bunker URL" };
                page.Children.Add(mode); page.Children.Add(material);
                Button("Set Up Identity", async () =>
                {
                    var data = new Dictionary<string, string> { ["mode"] = new[] { "generate", "import_nsec", "nip46" }[mode.SelectedIndex] };
                    if (mode.SelectedIndex > 0) data[mode.SelectedIndex == 1 ? "nsec" : "signer_url"] = material.Password;
                    material.Password = "";
                    Apply(await AskAsync("identity", data));
                }); break;
            case "configuration": Configuration(); break;
            case "verifying":
                Text("This check sends a small synthetic completion to the configured provider and may incur charges. It includes no user prompts or history.");
                Button("Run Live Check", async () => Apply(await AskAsync("verify", new { consent = true })));
                Button("Edit Configuration", () => { phase = "configuration"; return Task.CompletedTask; }, primary: false); break;
            case "activating":
                Text("The current configuration passed verification. Activation commits it to the daemon.");
                Button("Activate Daemon", async () => Apply(await AskAsync("activate"))); break;
            case "pairing":
                Text("Pair with the local daemon. The device key and token are protected by Windows.");
                Button("Trust and Pair", PairAsync, endpoint.Length > 0); break;
            case "service":
                Text("Setup is committed. Register and start the local service for this Windows account.");
                var login = new ToggleSwitch { Header = "Start new service at login", IsOn = autostart };
                login.Toggled += (_, _) => autostart = login.IsOn;
                page.Children.Add(login);
                Button("Resume Service Setup", ServiceAsync); Manual("Use Existing Daemon"); break;
            case "ready": Text("The local Metiq service is running and the paired profile is ready."); break;
        }
        void Configuration()
        {
            TextBox Entry(string header, string value = "")
            {
                var box = new TextBox { Header = header, Text = value };
                page.Children.Add(box); return box;
            }
            var read = Entry("Read relays (comma separated)");
            var write = Entry("Write relays (comma separated)");
            var workspace = Entry("Workspace folder", Path.Combine(HelperTrust.Profile, ".metiq", "workspace"));
            var provider = Entry("Provider", "openai");
            var model = Entry("Model");
            var secret = new PasswordBox { Header = "Provider API key" };
            page.Children.Add(secret);
            var baseUrl = Entry("Provider base URL (optional)");
            Button("Prepare Configuration", async () =>
            {
                var config = new Dictionary<string, string> { ["api_key"] = secret.Password, ["model"] = model.Text };
                if (!string.IsNullOrWhiteSpace(baseUrl.Text)) config["base_url"] = baseUrl.Text.Trim();
                var payload = new
                {
                    read_relays = read.Text.Split(',', StringSplitOptions.TrimEntries | StringSplitOptions.RemoveEmptyEntries),
                    write_relays = write.Text.Split(',', StringSplitOptions.TrimEntries | StringSplitOptions.RemoveEmptyEntries),
                    workspace_dir = workspace.Text,
                    providers = new Dictionary<string, object> { [provider.Text] = config }
                };
                secret.Password = "";
                Apply(await AskAsync("configure", payload));
            });
        }
    }
}
