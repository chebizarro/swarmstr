using System.Text.Json;

namespace Metiq;

public sealed class MemorySyncCeremony
{
    public const string EventName = "memory.sync.pairing";
    public static bool Supported(IOperatorConnection connection) => connection.SupportsEvent(EventName) &&
        new[] { "pair.start", "pair.accept", "pair.confirm", "connect.start", "disconnect", "devices.list" }
            .All(method => connection.Allows("memory.sync." + method));
    internal static bool SurfaceAvailable(IOperatorConnection connection) =>
        connection.Allows("memory.sync.status") || Supported(connection);
    // Pairing can be advertised before replication is configured. The daemon
    // remains the authority for whether its current key is local and copyable.
    internal static bool CanOfferKey(IOperatorConnection connection, bool local) =>
        Supported(connection) && (local || !connection.Allows("memory.sync.status"));
    private readonly List<JsonElement> early = [];
    private readonly HashSet<Uri> opened = [];
    private string? kind, id;
    public bool Active => kind is not null;
    public long Operation { get; private set; }
    public string? Code { get; private set; }
    public string? Invitation { get; private set; }
    public string Message { get; private set; } = "";
    public string[] Relays { get; private set; } = [];
    public long IgnoredOffers { get; private set; }
    public bool Begin(string type)
    {
        if (Active) return false;
        Operation++; kind = type; Message = "Waiting for the other device…";
        Relays = []; IgnoredOffers = 0;
        return true;
    }
    public void Started(JsonElement reply, Action<Uri> approve)
    {
        if (!Active) return;
        id = reply.String(kind == "pair" ? "pairingId" : "connectId");
        if (string.IsNullOrEmpty(id)) { Finish("The daemon did not return an operation ID."); return; }
        Invitation = reply.String("uri");
        ReadRelays(reply);
        var pending = early.ToArray();
        early.Clear();
        foreach (var item in pending) Receive(item, approve);
    }
    private void ReadRelays(JsonElement frame)
    {
        if (frame.TryGetProperty("relays", out var rows) && rows.ValueKind == JsonValueKind.Array)
            Relays = rows.EnumerateArray().Where(x => x.ValueKind == JsonValueKind.String).Select(x => x.GetString()!).ToArray();
    }
    private bool answered;
    public void Receive(JsonElement frame, Action<Uri> approve)
    {
        if (!Active || frame.ValueKind != JsonValueKind.Object || frame.String("kind") != kind ||
            frame.String("id") is not { } incoming) return;
        if (id is null)
        {
            if (early.Count == 32) Finish("Too many pairing events. Check the destination before trying again.");
            else early.Add(frame.Clone());
            return;
        }
        if (incoming != id) return;
        ReadRelays(frame);
        if (frame.TryGetProperty("ignoredOffers", out var count) && count.ValueKind == JsonValueKind.Number && count.TryGetInt64(out var n))
            IgnoredOffers = Math.Max(n, IgnoredOffers);
        switch (frame.String("state"))
        {
            case "authorize":
                Message = "Approve this connection in your signer.";
                if (Uri.TryCreate(frame.String("authUrl"), UriKind.Absolute, out var url) &&
                    url.Scheme is "http" or "https" && url.Host.Length > 0 && url.UserInfo.Length == 0 && opened.Add(url))
                    approve(url);
                break;
            case "compare" when kind == "pair" && !answered:
                if (frame.String("code") is { Length: 6 } code && code.All(char.IsAsciiDigit))
                { Code = code; Message = "Compare this code on both devices."; }
                break;
            case "transferring":
                answered = true; Code = null; Invitation = null; Message = "Copying the key…"; break;
            case "complete": Finish(kind == "pair" ? "Key copy complete." : "Signer connected."); break;
            case "failed":
                Finish(frame.String("reason") switch
                {
                    "codes_do_not_match" or "code_mismatch" => "The codes did not match. The copy ended.",
                    "pairing_expired" or "signer_invitation_expired" => "The invitation expired. Start again.",
                    "pairing_denied" => "The request was declined.",
                    "transfer_outcome_unknown_check_target" => "The outcome is unknown. Check the destination before trying again.",
                    { } reason => "The operation failed. Reason: " + reason,
                    _ => "The operation failed."
                });
                break;
        }
    }
    public object? Confirm(bool matches, string passphrase)
    {
        if (id is null || Code is null || answered || matches && passphrase.Length == 0) return null;
        answered = true; Code = null; Invitation = null;
        Message = matches ? "Waiting for confirmation on both devices…" : "Ending the copy…";
        return new { pairingId = id, matches, passphrase = matches ? passphrase : "" };
    }
    public void Finish(string message)
    {
        kind = null; id = null; Code = null; Invitation = null; answered = false;
        early.Clear(); opened.Clear(); Message = message;
    }
}
