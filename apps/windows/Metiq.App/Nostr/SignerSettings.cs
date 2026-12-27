using System.Runtime.InteropServices;
using System.Security.Cryptography;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App.Nostr;

internal sealed class SignerSettings : IDisposable
{
    private readonly SignerVault vault;
#if METIQ_EXPERIMENTAL_RELAY_CHAT
    private readonly RelayChatSettings chat;
    internal FrameworkElement RelayChatView => chat.View;
    private readonly bool qualification = !string.IsNullOrEmpty(Environment.GetEnvironmentVariable("METIQ_RELAY_CHAT_QUALIFICATION_ROOT"));
#endif
    private readonly CancellationTokenSource lifetime = new();
    private readonly PasswordBox bunker = new() { Header = "Bunker link", PasswordRevealMode = PasswordRevealMode.Hidden };
    private readonly TextBox relay = new() { Header = "Invite relay (wss://)" };
    private readonly TextBox invite = new() { Header = "Private signer invite — share only with your signer", IsReadOnly = true, Visibility = Visibility.Collapsed };
    private readonly InfoBar status = ShellStyle.Status();
    private readonly StackPanel actions = new() { Spacing = ShellStyle.SectionSpacing };
    private bool disposed;
    internal FrameworkElement View { get; }

    internal SignerSettings(string root)
    {
        vault = new(root);
#if METIQ_EXPERIMENTAL_RELAY_CHAT
        chat = new(vault, qualification);
#endif
        View = ShellStyle.Section("Nostr signer", actions, "Pair a remote signer for this Windows user");
        actions.Children.Add(ShellStyle.Heading("Pair with an invite"));
        actions.Children.Add(relay);
        Add("Create signer invite", PairInvite, primary: true);
        actions.Children.Add(invite);
        actions.Children.Add(ShellStyle.Heading("Use an existing bunker link"));
        actions.Children.Add(bunker);
        Add("Pair with bunker link", async cancel => {
            var uri = bunker.Password.Trim();
            bunker.Password = "";
            return await Task.Run(() => SignerBinding.Pair(vault, uri, cancel), cancel);
        });
        actions.Children.Add(ShellStyle.Heading("Saved signer"));
        Add("Resume or check saved signer", ResumeSigner);
        Add("Forget local signer", async cancel => {
            invite.Text = "";
#if METIQ_EXPERIMENTAL_RELAY_CHAT
            await chat.StopAsync();
#endif
            await Task.Run(vault.Forget, cancel);
            return null;
        });
        actions.Children.Add(status);
    }

    private void Add(string label, Func<CancellationToken, Task<string?>> operation, bool primary = false)
    {
        var button = new Button { Content = label };
        if (primary) ShellStyle.Primary(button);
        button.Click += async (_, _) => {
            var cancel = lifetime.Token;
            foreach (var item in actions.Children.OfType<Button>()) item.IsEnabled = false;
            ShellStyle.Show(status, "Working…");
            try
            {
                var key = await operation(cancel);
                if (!disposed) ShellStyle.Show(status, key is null ? "Local signer forgotten." : $"Verified signer identity: {key}", InfoBarSeverity.Success);
            }
            catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
            catch (Exception error) when (error is IOException or InvalidDataException or UnauthorizedAccessException or CryptographicException or
                DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or ArgumentException or
                InvalidOperationException or NotSupportedException)
            {
                if (!disposed) ShellStyle.Show(status, error is DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or NotSupportedException
                    ? "The native signer component is unavailable." : "The signer operation could not be completed.", InfoBarSeverity.Error);
            }
            finally { if (!disposed) foreach (var item in actions.Children.OfType<Button>()) item.IsEnabled = true; }
        };
        actions.Children.Add(button);
    }

    private async Task<string?> PairInvite(CancellationToken cancel)
    {
        if (!Uri.TryCreate(relay.Text.Trim(), UriKind.Absolute, out var endpoint) || !InviteEndpoint(endpoint) ||
            endpoint.UserInfo.Length != 0 || endpoint.Fragment.Length != 0 || endpoint.Query.Length != 0)
            throw new ArgumentException("Expected a secure relay URL.");

        var pending = await Task.Run(() => {
            Facade.RequireAbi();
            var url = Marshal.StringToCoTaskMemUTF8(endpoint.AbsoluteUri);
            try
            {
                var rc = Facade.Invite(ref url, 1, SignerBinding.Permissions, "Metiq", out var signer, out var uri);
                try
                {
                    Facade.Check(rc);
                    var link = Marshal.PtrToStringUTF8(uri) ?? throw new InvalidDataException("Missing invite URI.");
                    cancel.ThrowIfCancellationRequested();
                    return (Signer: signer, Uri: link, Record: vault.SaveInvite(signer));
                }
                catch { signer.Dispose(); throw; }
                finally { Facade.FreeSecretString(uri); }
            }
            finally { Marshal.FreeCoTaskMem(url); }
        }, cancel);
        return await AwaitInvite(pending.Signer, pending.Uri, pending.Record, cancel);
    }

    private bool InviteEndpoint(Uri endpoint)
    {
#if METIQ_EXPERIMENTAL_RELAY_CHAT
        if (qualification && endpoint.IsLoopback && endpoint.Scheme == "ws") return true;
#endif
        return endpoint.Scheme == "wss";
    }

    private async Task<string?> ResumeSigner(CancellationToken cancel)
    {
        if (!vault.HasInvite()) return await Task.Run(() => SignerBinding.Reconnect(vault, cancel), cancel);
        var saved = await Task.Run(() => vault.ImportInvite(revealPending: true), cancel);
        return await AwaitInvite(saved.Signer, saved.Uri, saved.Record, cancel);
    }

    private async Task<string> AwaitInvite(Facade.Signer signer, string? link, byte[] record, CancellationToken cancel)
    {
        try
        {
            cancel.ThrowIfCancellationRequested();
            var pairing = Task.Run(() => {
                if (link is not null)
                    _ = Facade.Take(Facade.Await(signer, 120_000, out var peer), peer);
                cancel.ThrowIfCancellationRequested();
                var identity = SignerBinding.Identity(signer);
                cancel.ThrowIfCancellationRequested();
                if (link is not null) vault.SaveInvite(signer, record);
                return identity;
            }, cancel);
            if (link is not null)
            {
                invite.Text = link;
                invite.Visibility = Visibility.Visible;
            }
            return await pairing;
        }
        finally
        {
            invite.Text = "";
            invite.Visibility = Visibility.Collapsed;
            await Task.Run(signer.Dispose);
        }
    }

    public void Dispose()
    {
        disposed = true;
#if METIQ_EXPERIMENTAL_RELAY_CHAT
        chat.Dispose();
#endif
        lifetime.Cancel();
        lifetime.Dispose();
        bunker.Password = "";
        invite.Text = "";
    }
}
