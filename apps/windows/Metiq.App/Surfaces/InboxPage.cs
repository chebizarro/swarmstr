using System.Globalization;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class InboxPage(DaemonContext context, IOperatorConnection connection) : IDisposable
{
    private readonly long generation = context.Generation;
    private readonly CancellationTokenSource lifetime = new();
    private CancellationTokenSource? read;
    private long revision = -1;
    private ContentDialog? dialog;
    private readonly TextBlock decisionNotice = Text("");
    private bool disposed;
    internal StackPanel View { get; } = new() { Spacing = 8 };
    internal bool Matches(DaemonContext? owner) => !disposed && owner == context && owner.Status == "ready" &&
        owner.Connection == connection && owner.Generation == generation;

    internal void Update()
    {
        if (!Matches(context) || revision == context.InboxRevision) return;
        revision = context.InboxRevision;
        Reload();
    }

    internal void Refresh()
    {
        if (Matches(context) && read is null) Reload();
    }

    private void Reload()
    {
        read?.Cancel();
        var request = CancellationTokenSource.CreateLinkedTokenSource(lifetime.Token);
        read = request;
        View.Children.Clear();
        View.Children.Add(decisionNotice);
        _ = LoadAsync(request, revision);
    }

    private async Task LoadAsync(CancellationTokenSource request, long expected)
    {
        try
        {
            var omitted = new List<string>();
            foreach (var kind in Enum.GetValues<InboxKind>())
            {
                if (!Matches(context) || revision != expected || request.IsCancellationRequested) return;
                var title = kind switch { InboxKind.Execution => "Execution approvals", InboxKind.Plugin => "Plugin approvals", InboxKind.Question => "Questions", _ => "Operator input" };
                var access = DesktopInbox.ReadAvailability(connection, kind);
                if (access != ManagementAvailability.Available)
                {
                    omitted.Add(title);
                    continue;
                }
                View.Children.Add(ShellStyle.Heading(title));
                var note = Text("Loading…");
                View.Children.Add(note);
                try
                {
                    var rows = await DesktopInbox.ReadAsync(connection, kind, request.Token);
                    if (!Matches(context) || revision != expected || request.IsCancellationRequested) return;
                    note.Text = rows.Length switch { 0 => "No pending requests", 1 => "1 pending request", _ => $"{rows.Length} pending requests" };
                    foreach (var row in rows)
                    {
                        var button = new Button { Content = "Review request…", IsEnabled = DesktopInbox.WriteAvailability(connection, kind) == ManagementAvailability.Available };
                        button.Click += async (_, _) => await ReviewAsync(row);
                        View.Children.Add(Text(Describe(row)));
                        View.Children.Add(button);
                    }
                }
                catch (GatewayException error) { if (Matches(context) && revision == expected) note.Text = Management.ErrorText(error); }
            }
            if (omitted.Count != 0 && Matches(context) && revision == expected)
            {
                var unavailable = ShellStyle.Status();
                ShellStyle.Show(unavailable, $"Unavailable for this connection: {string.Join(", ", omitted)}.");
                View.Children.Add(unavailable);
            }
        }
        catch (OperationCanceledException) when (request.IsCancellationRequested) { }
        finally { if (ReferenceEquals(read, request)) read = null; request.Dispose(); }
    }

    private static TextBlock Text(string value) => new() { Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };
    private static JsonElement Field(JsonElement row, string key) => row.TryObjectProperty(key, out var value) ? value : default;
    private static bool Flag(JsonElement row, string key) => Field(row, key).ValueKind == JsonValueKind.True;
    private static IEnumerable<JsonElement> Array(JsonElement row, string key) =>
        Field(row, key) is { ValueKind: JsonValueKind.Array } values ? values.EnumerateArray().ToArray() : [];

    private static string Describe(InboxPrompt row) => row.Kind switch
    {
        InboxKind.Execution => string.Join("\n", new[] { row.Payload.Text("commandText") ?? row.Payload.Text("command"),
            row.Payload.Text("host"), row.Payload.Text("canonical_cwd") ?? row.Payload.Text("cwd") }.OfType<string>()),
        InboxKind.Plugin => $"{row.Payload.Text("pluginId")} — {row.Payload.Text("action")}\n{row.Payload.Text("reason")}",
        InboxKind.Question => "Question from Metiq",
        _ => $"{row.Payload.Text("server") ?? row.Payload.Text("target")} {row.Payload.Text("tool")}\n{row.Payload.Text("message")}"
    };

    private static Func<string> Entry(StackPanel parent, string name, bool secret)
    {
        if (secret) { var input = new PasswordBox { Header = name }; parent.Children.Add(input); return () => input.Password; }
        var text = new TextBox { Header = name };
        parent.Children.Add(text);
        return () => text.Text;
    }

    private static Func<object?>? Question(StackPanel parent, JsonElement row)
    {
        var answers = new Dictionary<string, Func<string[]>>(StringComparer.Ordinal);
        foreach (var prompt in Array(row, "questions").Take(32))
        {
            if (prompt.Text("questionId") is not { Length: > 0 } id || answers.ContainsKey(id)) return null;
            parent.Children.Add(Text(prompt.Text("question") ?? "Question"));
            var options = Array(prompt, "options").Select(option => option.Text("label")).OfType<string>().Distinct().ToArray();
            Func<string[]> selected = () => [];
            bool multiple = Flag(prompt, "multiSelect");
            if (options.Length != 0 && multiple)
            {
                var checks = options.Select(label => new CheckBox { Content = label }).ToArray();
                foreach (var check in checks) parent.Children.Add(check);
                selected = () => checks.Where(check => check.IsChecked == true).Select(check => (string)check.Content).ToArray();
            }
            else if (options.Length != 0)
            {
                var dropdown = new ComboBox { ItemsSource = options, Header = "Choose an option" };
                parent.Children.Add(dropdown);
                selected = () => dropdown.SelectedItem is string answer ? [answer] : [];
            }
            var typed = options.Length == 0 || Flag(prompt, "isOther") ? Entry(parent, "Answer", Flag(prompt, "isSecret")) : () => "";
            answers.Add(id, () => typed().Trim() is { Length: > 0 } answer ? (multiple ? [..selected(), answer] : [answer]) : selected());
        }
        return answers.Count == 0 ? null : () =>
        {
            var values = answers.ToDictionary(item => item.Key, item => item.Value());
            if (values.Values.Any(items => items.Length == 0)) throw new FormatException();
            return values;
        };
    }

    private static Func<object?>? Operator(StackPanel parent, JsonElement row)
    {
        if (row.Text("kind") == "skill-warning") return () => null;
        if (row.Text("kind") != "mcp-elicitation") return null;
        if (row.Text("mode") == "url") { parent.Children.Add(Text(row.Text("url") ?? "")); return () => null; }
        if (row.Text("mode") != "form") return null;
        var schema = Field(row, "schema");
        var fields = Field(schema, "properties");
        var required = Array(schema, "required").Where(v => v.ValueKind == JsonValueKind.String).Select(v => v.GetString()).ToHashSet();
        var collect = new List<(string Name, string Type, Func<string> Value)>();
        if (fields.ValueKind == JsonValueKind.Object)
        {
            foreach (var property in fields.EnumerateObject())
            {
                var field = property.Value;
                if (collect.Count == 32 || field.Text("type") is not ("string" or "boolean" or "number" or "integer")) return null;
                collect.Add((property.Name, field.Text("type")!, Entry(parent, property.Name, Flag(field, "writeOnly") || field.Text("format") == "password")));
            }
        }
        return () =>
        {
            var values = new Dictionary<string, object>();
            foreach (var field in collect)
            {
                string value = field.Value();
                if (value.Length == 0 && !(field.Type == "string" && required.Contains(field.Name))) continue;
                values[field.Name] = field.Type switch
                {
                    "string" => value,
                    "boolean" => bool.Parse(value),
                    "integer" => long.Parse(value, CultureInfo.InvariantCulture),
                    _ => double.TryParse(value, NumberStyles.Float, CultureInfo.InvariantCulture, out double n) && double.IsFinite(n)
                        ? n : throw new FormatException()
                };
            }
            return values;
        };
    }

    private async Task ReviewAsync(InboxPrompt row)
    {
        bool Current() => Matches(context);
        if (!Current() || dialog is not null) return;
        decisionNotice.Text = "";
        var box = new StackPanel { Spacing = 8 };
        box.Children.Add(Text(Describe(row)));
        var request = new ContentDialog { XamlRoot = View.XamlRoot, Title = "Review request", CloseButtonText = "Close", DefaultButton = ContentDialogButton.Close };
        Func<object?>? value = null;
        string[] choices;
        switch (row.Kind)
        {
            case InboxKind.Execution: choices = Array(row.Payload, "allowedDecisions").Where(d => d.ValueKind == JsonValueKind.String)
                    .Select(d => d.GetString()!).Where(d => d is "allow-once" or "allow-always" or "deny" or "approve").ToArray(); break;
            case InboxKind.Plugin: choices = ["approve", "deny"]; break;
            case InboxKind.Question: value = Question(box, row.Payload); choices = value is null ? [] : ["answer", "cancel"]; break;
            default: value = Operator(box, row.Payload); choices = value is null ? [] : ["accept", "decline", "cancel"]; break;
        }
        var select = new ComboBox { Header = "Decision", ItemsSource = choices };
        if (choices.Length != 0) { box.Children.Add(select); request.PrimaryButtonText = "Confirm decision"; }
        else box.Children.Add(Text("This request type is unavailable."));
        request.IsPrimaryButtonEnabled = false;
        select.SelectionChanged += (_, _) => request.IsPrimaryButtonEnabled = select.SelectedItem is not null;
        request.Content = new ScrollViewer { Content = box, MaxHeight = 420 };
        dialog = request;
        try
        {
            if (await request.ShowAsync() != ContentDialogResult.Primary || !Current() || select.SelectedItem is not string decision) return;
            var content = decision is "answer" or "accept" ? value?.Invoke() : null;
            await DesktopInbox.ResolveAsync(connection, row, decision, content, Current, lifetime.Token);
            if (Current()) Reload();
        }
        catch (GatewayException error) { if (Current()) decisionNotice.Text = Management.ErrorText(error); }
        catch (Exception error) when (error is FormatException or OverflowException) { if (Current()) decisionNotice.Text = "Enter a valid answer."; }
        catch (OperationCanceledException) when (disposed) { }
        finally { dialog = null; }
    }

    public void Dispose()
    {
        disposed = true;
        dialog?.Hide();
        lifetime.Cancel();
        lifetime.Dispose();
    }
}
