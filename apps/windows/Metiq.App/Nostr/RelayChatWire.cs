using System.Runtime.CompilerServices;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;

namespace Metiq.App.Nostr;

// ABI 2 owns seal/rumor admission and the remote signer. The pinned core DLL
// supplies general NIP-01 verification and canonical IDs, which the facade
// does not expose. Do not replace these calls with managed crypto.
internal static partial class NostrEvent
{
    private const string Dll = "libnostr.dll";
    private const DllImportSearchPath Search = DllImportSearchPath.AssemblyDirectory |
        DllImportSearchPath.UseDllDirectoryForDependencies | DllImportSearchPath.System32;

    [LibraryImport(Dll, EntryPoint = "nostr_event_new")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial IntPtr New();
    [LibraryImport(Dll, EntryPoint = "nostr_event_free")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial void Free(IntPtr ev);
    [LibraryImport(Dll, EntryPoint = "nostr_event_deserialize_signed", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial int ReadSigned(IntPtr ev, string json, IntPtr error);
    [LibraryImport(Dll, EntryPoint = "nostr_event_deserialize_unsigned", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial int ReadUnsigned(IntPtr ev, string json, IntPtr error);
    [LibraryImport(Dll, EntryPoint = "nostr_event_validate")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial int Validate(IntPtr ev, IntPtr id);
    [LibraryImport(Dll, EntryPoint = "nostr_event_compute_id")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial int ComputeId(IntPtr ev, [Out] byte[] id);

    internal static bool Verified(string json)
    {
        Facade.RequireAbi();
        var ev = New();
        if (ev == IntPtr.Zero) throw new OutOfMemoryException();
        try { return !json.Contains('\0') && ReadSigned(ev, json, IntPtr.Zero) == 0 && Validate(ev, IntPtr.Zero) == 0; }
        finally { Free(ev); }
    }

    internal static string Id(string unsigned)
    {
        var ev = New();
        if (ev == IntPtr.Zero) throw new OutOfMemoryException();
        try
        {
            var id = new byte[65];
            Facade.Check(ReadUnsigned(ev, unsigned, IntPtr.Zero));
            Facade.Check(ComputeId(ev, id));
            return Encoding.ASCII.GetString(id, 0, 64);
        }
        finally { Free(ev); }
    }
}

internal sealed record ChatRun(string Message, string Session, string Run, long Sequence, string State, string Text)
{
    internal bool Terminal => State is "final" or "aborted" or "error";
}

internal static class RelayChatWire
{
    internal const long History = 72 * 3600;
    internal static bool IsKey(string? key) => key is { Length: 64 } && key.All(c => c is >= '0' and <= '9' or >= 'a' and <= 'f');
    internal static bool IsRef(string? value) => value is { Length: >= 1 and <= 128 } &&
        value.All(c => char.IsAsciiLetterOrDigit(c) || c is '.' or '_' or ':' or '-');
    internal static long Now => DateTimeOffset.UtcNow.ToUnixTimeSeconds();
    private static bool Current(JsonElement ev, long now) => ev.GetProperty("created_at").GetInt64() is var time &&
        time >= now - History && time <= now + 300;
    private static string String(JsonElement ev, string field) => ev.GetProperty(field).GetString() ?? throw Invalid();
    private static InvalidDataException Invalid() => new("Invalid relay chat envelope or payload.");

    private static bool Tags(JsonElement ev, string[][] expected) => ev.GetProperty("tags").EnumerateArray()
        .Select(tag => tag.EnumerateArray().Select(value => value.GetString())).SequenceEqual(expected, TagComparer.Instance);

    private sealed class TagComparer : IEqualityComparer<IEnumerable<string?>>
    {
        internal static readonly TagComparer Instance = new();
        public bool Equals(IEnumerable<string?>? x, IEnumerable<string?>? y) => x is not null && y is not null && x.SequenceEqual(y);
        public int GetHashCode(IEnumerable<string?> obj) => throw new NotSupportedException(); // SequenceEqual only
    }

    internal static bool CheckOuter(JsonElement outer, string recipient, long now) =>
        outer.GetProperty("kind").GetInt32() == 1059 && Current(outer, now) && Tags(outer, [["p", recipient]]) &&
        NostrEvent.Verified(outer.GetRawText());

    internal static (string Id, string Content) Open(JsonElement outer, string recipient, string author, uint kind, long now,
        Func<string, string, string> decrypt)
    {
        if (!CheckOuter(outer, recipient, now)) throw Invalid();
        var sealClear = decrypt(String(outer, "pubkey"), String(outer, "content"));
        if (Encoding.UTF8.GetByteCount(sealClear) > 48 * 1024 || sealClear.Contains('\0')) throw Invalid();
        var seal = Facade.Take(Facade.VerifySeal(outer.GetRawText(), recipient, sealClear, out var canonical), canonical);
        using var sealDoc = JsonDocument.Parse(seal);
        var s = sealDoc.RootElement;
        if (String(s, "pubkey") != author || !Current(s, now)) throw Invalid();
        var rumorClear = decrypt(author, String(s, "content"));
        if (Encoding.UTF8.GetByteCount(rumorClear) > 48 * 1024 || rumorClear.Contains('\0')) throw Invalid();
        var rumor = Facade.Take(Facade.VerifyRumor(seal, recipient, kind, rumorClear, out canonical), canonical);
        using var rumorDoc = JsonDocument.Parse(rumor);
        var r = rumorDoc.RootElement;
        if (!Current(r, now) || !Tags(r, [["p", recipient]])) throw Invalid();
        return (String(r, "id"), String(r, "content"));
    }

    internal static ChatRun Run(string content, string session)
    {
        if (Encoding.UTF8.GetByteCount(content) > 26 * 1024) throw Invalid();
        using var doc = JsonDocument.Parse(content);
        var run = doc.RootElement;
        var names = new HashSet<string>(StringComparer.Ordinal) { "v", "message_id", "session", "run_id", "seq", "state", "text" };
        foreach (var field in run.EnumerateObject()) if (!names.Remove(field.Name)) throw Invalid();
        if (names.Count != 0 || run.GetProperty("v").GetInt32() != 1) throw Invalid();
        var msg = String(run, "message_id");
        var id = String(run, "run_id");
        var state = String(run, "state");
        var text = String(run, "text");
        var seq = run.GetProperty("seq").GetInt64();
        if (String(run, "session") != session || !IsRef(session) || !IsRef(msg) || !IsRef(id) ||
            seq is < 1 or > 9007199254740991 || Encoding.UTF8.GetByteCount(text) > 4096 ||
            state is not ("status" or "delta" or "final" or "aborted" or "error") ||
            (state is "status" or "aborted" or "error" && text.Length != 0)) throw Invalid();
        return new(msg, session, id, seq, state, text);
    }

    internal static JsonElement Sign(Facade.Signer signer, string author, int kind, long created_at, string[][] tags, string content)
    {
        var json = JsonSerializer.Serialize(new { pubkey = author, kind, created_at, tags, content });
        var signed = Facade.Take(Facade.Sign(signer, json, out var value), value);
        using var doc = JsonDocument.Parse(signed);
        if (!NostrEvent.Verified(signed) || String(doc.RootElement, "id") != NostrEvent.Id(json)) throw Invalid();
        return doc.RootElement.Clone();
    }

    internal static JsonElement Wrap(Facade.Signer signer, string author, string daemon, string session, string message, string text)
    {
        if (string.IsNullOrWhiteSpace(text) || Encoding.UTF8.GetByteCount(text) > 4096) throw Invalid();
        var content = JsonSerializer.Serialize(new { v = 1, message_id = message, session, text });
        string[][] tags = [["p", daemon]];
        var created_at = Now;
        var unsigned = JsonSerializer.Serialize(new { pubkey = author, kind = 1450, created_at, tags, content });
        var rumor = JsonSerializer.Serialize(new { id = NostrEvent.Id(unsigned), pubkey = author, kind = 1450, created_at, tags, content });
        var cipher = Facade.Take(Facade.RemoteEncrypt(signer, daemon, rumor, out var value), value);
        var seal = Sign(signer, author, 13, created_at - System.Security.Cryptography.RandomNumberGenerator.GetInt32(172801), [], cipher);
        var wrap = Facade.Take(Facade.WrapSeal(seal.GetRawText(), daemon, out value), value);
        using var doc = JsonDocument.Parse(wrap);
        return doc.RootElement.Clone();
    }
}
