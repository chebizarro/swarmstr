using System.Runtime.InteropServices;
using System.Security.Cryptography;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App.Nostr;

internal sealed class SignerSettings : IDisposable
{
    private readonly SignerVault vault;
    private readonly CancellationTokenSource lifetime = new();
    private readonly PasswordBox bunker = new() { Header = "Bunker link", PasswordRevealMode = PasswordRevealMode.Hidden };
    private readonly TextBox relay = new() { Header = "Invite relay (wss://)" };
    private readonly TextBox invite = new() { Header = "Private signer invite — share only with your signer", IsReadOnly = true, Visibility = Visibility.Collapsed };
    private readonly TextBlock status = new() { TextWrapping = TextWrapping.Wrap };
    private readonly StackPanel actions = new() { Spacing = 8 };
    private Facade.Signer? activeInvite;
    private bool disposed;
    internal FrameworkElement View { get; }

    internal SignerSettings(string root)
    {
        vault = new(root);
        View = new Expander { Header = "Nostr signer", HorizontalAlignment = HorizontalAlignment.Stretch, Content = actions };
        actions.Children.Add(new TextBlock {
            Text = "Pair a remote signer independently of your daemon account. A signer invite lasts only while this page is open.",
            TextWrapping = TextWrapping.Wrap
        });
        actions.Children.Add(bunker);
        Add("Pair with bunker link", async cancel => {
            var uri = bunker.Password.Trim();
            bunker.Password = "";
            return await Task.Run(() => SignerBinding.Pair(vault, uri, cancel), cancel);
        });
        Add("Check saved signer", cancel => Task.Run<string?>(() => SignerBinding.Reconnect(vault, cancel), cancel));
        actions.Children.Add(relay);
        Add("Create signer invite", PairInvite);
        actions.Children.Add(invite);
        Add("Forget local signer", async cancel => {
            CloseInvite();
            await Task.Run(vault.Forget, cancel);
            return null;
        });
        actions.Children.Add(status);
    }

    private void Add(string label, Func<CancellationToken, Task<string?>> operation)
    {
        var button = new Button { Content = label };
        button.Click += async (_, _) => {
            var cancel = lifetime.Token;
            foreach (var item in actions.Children.OfType<Button>()) item.IsEnabled = false;
            status.Text = "Working…";
            try
            {
                var key = await operation(cancel);
                if (!disposed) status.Text = key is null ? "Local signer forgotten." : $"Verified signer identity: {key}";
            }
            catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
            catch (Exception error) when (error is IOException or InvalidDataException or UnauthorizedAccessException or CryptographicException or
                DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or ArgumentException or
                InvalidOperationException or NotSupportedException)
            {
                if (!disposed) status.Text = error is DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or NotSupportedException
                    ? "The native signer component is unavailable." : "The signer operation could not be completed.";
            }
            finally { if (!disposed) foreach (var item in actions.Children.OfType<Button>()) item.IsEnabled = true; }
        };
        actions.Children.Add(button);
    }

    private async Task<string?> PairInvite(CancellationToken cancel)
    {
        CloseInvite();
        if (!Uri.TryCreate(relay.Text.Trim(), UriKind.Absolute, out var endpoint) || endpoint.Scheme != "wss" ||
            endpoint.UserInfo.Length != 0 || endpoint.Fragment.Length != 0 || endpoint.Query.Length != 0)
            throw new ArgumentException("Expected a secure relay URL.");

        var pending = await Task.Run(() => {
            Facade.RequireAbi();
            var url = Marshal.StringToCoTaskMemUTF8(endpoint.AbsoluteUri);
            try
            {
                var rc = Facade.Invite(ref url, 1, SignerBinding.Permissions, "Metiq", out var signer, out var uri);
                try { return (signer, uri: Facade.Take(rc, uri)); }
                catch { signer.Dispose(); throw; }
            }
            finally { Marshal.FreeCoTaskMem(url); }
        }, cancel);
        try
        {
            cancel.ThrowIfCancellationRequested();
            var pairing = Task.Run(() => {
                _ = Facade.Take(Facade.Await(pending.signer, 120_000, out var peer), peer);
                cancel.ThrowIfCancellationRequested();
                return SignerBinding.Identity(pending.signer);
            }, cancel);
            invite.Text = pending.uri;
            invite.Visibility = Visibility.Visible;
            var identity = await pairing;
            cancel.ThrowIfCancellationRequested();
            activeInvite = pending.signer;
            return identity;
        }
        finally
        {
            if (activeInvite != pending.signer) await Task.Run(pending.signer.Dispose);
            invite.Text = "";
            invite.Visibility = Visibility.Collapsed;
        }
    }

    private void CloseInvite()
    {
        if (activeInvite is { } old) _ = Task.Run(old.Dispose);
        activeInvite = null;
    }

    public void Dispose()
    {
        disposed = true;
        lifetime.Cancel();
        lifetime.Dispose();
        bunker.Password = "";
        invite.Text = "";
        CloseInvite();
    }
}
