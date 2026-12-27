using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class PendingEditsView : IDisposable
{
    private readonly Button review = new() { Content = "Review Pending Edits…", Visibility = Visibility.Collapsed };
    private readonly TextBlock notice = new() { TextWrapping = TextWrapping.Wrap };
    private readonly CancellationTokenSource lifetime = new();
    private DaemonContext? context;
    private IOperatorConnection? owner;
    private long generation = -1, revision = -1;
    private IReadOnlyList<DesktopPendingEdits.Edit> rows = [];
    private ContentDialog? dialog;
    internal StackPanel Content { get; } = new();
    internal static long Now => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();

    internal PendingEditsView()
    {
        Content.Children.Add(review); Content.Children.Add(notice);
        review.Click += (_, _) => _ = ShowAsync();
        Content.Loaded += (_, _) => _ = ShowAsync(automatic: true);
    }

    internal void Update(DaemonContext? next)
    {
        var connection = next?.Status == "ready" && next.Storage?.Enabled == true ? next.Connection : null;
        var gen = next?.Generation ?? -1;
        var rev = next?.PendingEditRevision ?? -1;
        if (context == next && owner == connection && generation == gen && revision == rev) return;
        if (context != next || owner != connection || generation != gen) dialog?.Hide();
        context = next; owner = connection; generation = gen; revision = rev;
        rows = []; review.Visibility = Visibility.Collapsed; notice.Text = "";
        if (next?.Storage?.PendingDevice is not null && connection is not null) _ = LoadAsync(next, connection, gen, rev);
    }

    private bool Current(DaemonContext c, IOperatorConnection connection, long gen) =>
        !lifetime.IsCancellationRequested && c == context && owner == connection && c.Connection == connection && c.Status == "ready" && gen == c.Generation;

    private async Task LoadAsync(DaemonContext c, IOperatorConnection connection, long gen, long rev)
    {
        try
        {
            var saved = await c.Storage!.ReviewPendingEditsAsync(connection, lifetime.Token);
            if (!Current(c, connection, gen) || revision != rev) return;
            rows = saved;
            review.Content = $"Review Pending Edits ({rows.Count})…";
            review.Visibility = rows.Count == 0 ? Visibility.Collapsed : Visibility.Visible;
            _ = ShowAsync(automatic: true);
        }
        catch (Exception error) when (Expected(error))
        { if (Current(c, connection, gen)) notice.Text = "Pending edits could not be loaded."; }
    }

    internal static async Task Revise(DaemonContext c, DesktopPendingEdits.Edit row, HashSet<string> keep,
        JsonElement freshBase = default, JsonElement current = default)
    {
        var storage = c.Storage ?? throw new GatewayException("closed");
        var device = storage.PendingDevice ?? throw new GatewayException("closed");
        await storage.UsePendingEditsAsync(device, edits => { edits.Revise(row, keep, Now, freshBase, current); return true; });
        c.PendingEditsChanged();
    }

    private async Task ShowAsync(bool automatic = false)
    {
        if (owner is not { } connection || context is not { } c || dialog is not null || rows.Count == 0 ||
            !Content.IsLoaded || Content.XamlRoot is not { } root) return;
        var gen = generation;
        if (!Current(c, connection, gen) || (automatic && !c.ClaimPendingReview(connection, gen, hasRows: true))) return;
        var saved = rows;
        var panel = new StackPanel { Spacing = 8 };
        panel.Children.Add(Label("Nothing is submitted until Apply is chosen."));
        var selected = new List<(CheckBox Box, DesktopPendingEdits.Edit Row)>();
        var prompt = new ContentDialog { Title = "Review Pending Edits", PrimaryButtonText = "Apply Selected",
            SecondaryButtonText = "Apply All Ready Drafts", CloseButtonText = "Close", XamlRoot = root,
            Content = new ScrollViewer { Content = panel, MaxHeight = 460 }, IsPrimaryButtonEnabled = false };
        dialog = prompt;
        DesktopPendingEdits.Edit? resolving = null;
        bool refresh = false;
        void UpdateSelection() => prompt.IsPrimaryButtonEnabled = selected.Any(item => item.Box.IsChecked == true);
        foreach (var row in saved)
        {
            var config = row.Target.TaskId is null;
            var ready = row.State == "draft" && (config ? SettingsContract.Availability(connection, SettingsOperation.Patch) == ManagementAvailability.Available :
                TasksContract.Allows(connection, TasksContract.Edit, "tasks.update"));
            if (ready)
            {
                var box = new CheckBox { Content = row.Target.Resource };
                selected.Add((box, row));
                box.Checked += (_, _) => UpdateSelection(); box.Unchecked += (_, _) => UpdateSelection();
                panel.Children.Add(box);
            }
            else panel.Children.Add(Label($"{row.Target.Resource}: {row.State}"));
            var fields = DesktopPendingEdits.Assignments(row);
            foreach (var (field, value) in fields) panel.Children.Add(Label($"{field}: {Display(value)}"));
            if (row.State == "conflict" || row.FailureCode == "schema_changed")
            {
                if (row.FailureCode == "schema_changed") panel.Children.Add(Label($"Schema changed: {Display(row.Body.At("invalid_fields"))}"));
                var resolve = new Button { Content = "Review Concurrent Changes…" };
                resolve.Click += (_, _) => { resolving = row; prompt.Hide(); };
                panel.Children.Add(resolve);
            }
            if (row.State != "submitting")
            {
                var discard = new Button { Content = $"Discard {row.Target.Resource} Draft" };
                discard.Click += async (_, _) => {
                    if (!Current(c, connection, gen)) return;
                    prompt.Hide();
                    try { await Revise(c, row, []); } catch (Exception error) when (Expected(error)) { notice.Text = "Draft not discarded."; }
                };
                panel.Children.Add(discard);
            }
        }
        prompt.IsSecondaryButtonEnabled = selected.Count != 0;
        try
        {
            var result = await prompt.ShowAsync();
            if (resolving is not null && Current(c, connection, gen))
            {
                dialog = null;
                await ResolveAsync(c, connection, gen, root, resolving);
                return;
            }
            if (result is not (ContentDialogResult.Primary or ContentDialogResult.Secondary)) return;
            refresh = true;
            foreach (var (box, row) in selected)
            {
                if (!Current(c, connection, gen)) return;
                if (result == ContentDialogResult.Primary && box.IsChecked != true) continue;
                var outcome = await c.Storage!.SubmitPendingEditAsync(connection, row, Now, lifetime.Token);
                if (Current(c, connection, gen)) c.PendingEditApplied(row.Target, outcome);
            }
        }
        catch (System.Runtime.InteropServices.COMException) when (automatic && !refresh)
        { /* Another dialog can own the XamlRoot; leave the review button available. */ }
        catch (Exception error) when (Expected(error)) { if (Current(c, connection, gen)) notice.Text = "Apply was not confirmed."; }
        finally
        {
            if (dialog == prompt) dialog = null;
            if (refresh && Current(c, connection, gen)) c.PendingEditsChanged();
            if (!Current(c, connection, gen)) _ = ShowAsync(automatic: true);
        }
    }

    private async Task ResolveAsync(DaemonContext c, IOperatorConnection connection, long gen, XamlRoot root, DesktopPendingEdits.Edit row)
    {
        try
        {
            var config = row.Target.TaskId is null;
            var fresh = config ? await SettingsContract.CallAsync(connection, SettingsOperation.Read, new { }, lifetime.Token) :
                (await TasksContract.Call(connection, TasksContract.Read, "tasks.get", new { task_id = row.Target.TaskId }, lifetime.Token)).At("task");
            if (!Current(c, connection, gen) || (!config && fresh.String("task_id") != row.Target.TaskId)) return;
            var values = config ? fresh.At("values") : fresh;
            var basis = fresh.GetProperty(config ? "baseHash" : "revision");
            var choices = new Dictionary<string, ComboBox>();
            var panel = new StackPanel { Spacing = 8 };
            var prompt = new ContentDialog { Title = "Review Concurrent Changes", Content = new ScrollViewer { Content = panel, MaxHeight = 460 },
                XamlRoot = root, PrimaryButtonText = "Rebase Draft", CloseButtonText = "Cancel", IsPrimaryButtonEnabled = false };
            foreach (var (field, mine) in DesktopPendingEdits.Assignments(row))
            {
                panel.Children.Add(Label($"{field}\nOriginal: {Display(row.Body.At("originals").At(field))}\nDraft: {Display(mine)}\nCurrent: {Display(values.At(field))}"));
                var choice = new ComboBox { Header = $"Resolve {field}", ItemsSource = new[] { "Keep Current", "Use Draft" }, PlaceholderText = "Choose…" };
                choices[field] = choice;
                choice.SelectionChanged += (_, _) => prompt.IsPrimaryButtonEnabled = choices.Values.All(item => item.SelectedIndex >= 0);
                panel.Children.Add(choice);
            }
            if (choices.Count == 0 || dialog is not null) return;
            dialog = prompt;
            try
            {
                if (await prompt.ShowAsync() == ContentDialogResult.Primary && Current(c, connection, gen))
                    await Revise(c, row, choices.Where(pair => pair.Value.SelectedIndex == 1).Select(pair => pair.Key).ToHashSet(), basis, values);
            }
            finally { dialog = null; }
        }
        catch (Exception error) when (Expected(error)) { if (Current(c, connection, gen)) notice.Text = "Could not review current values."; }
    }

    private static TextBlock Label(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap };
    private static string Display(JsonElement value) => value.ValueKind == JsonValueKind.Undefined ? "Unavailable" : value.ToString();
    private static bool Expected(Exception error) => error is GatewayException or ArgumentException or InvalidOperationException or
        KeyNotFoundException or OperationCanceledException or IOException or JsonException or Microsoft.Data.Sqlite.SqliteException;
    public void Dispose() { lifetime.Cancel(); dialog?.Hide(); lifetime.Dispose(); }
}
