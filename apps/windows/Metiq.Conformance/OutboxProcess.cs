using System.Runtime.Versioning;
using System.Text.Json.Nodes;

namespace Metiq.Conformance;

[SupportedOSPlatform("windows")]
internal static class OutboxProcess
{
    internal static void Run(string root, Guid profile, Guid credential, string recover)
    {
        var binding = new DesktopCacheBinding(profile, credential, "authenticated-device", "operator");
        var sending = recover == "send";
        using var store = DesktopStore.Open(Path.Combine(root, "cache"), binding,
            sending ? binding : null, true, new DpapiVault(root).DesktopCacheKeys());
        var outbox = new DesktopOutbox(store, binding);
        var idle = new HashSet<string> { "s" };
        if (sending)
        {
            Guid id = outbox.Enqueue("s", "hello", null, true);
            outbox.Drain(binding, idle, false, (method, parameters) =>
            {
                Require(method == "chat.submit" && parameters["clientMessageId"]?.GetValue<string>() == id.ToString()
                    && store.OutboxRows(binding).Single().State == DesktopOutbox.State.Sending);
                Console.WriteLine(id);
                Console.Out.Flush();
                Console.ReadLine(); // Parent keeps stdin open and terminates us before a reply.
                throw new InvalidOperationException("Sender was not terminated");
            });
            throw new InvalidOperationException("Sender did not dispatch");
        }
        var expected = Guid.Parse(recover);
        int requests = 0;
        for (int i = 0; i < 2; i++)
            outbox.Drain(binding, idle, true, (method, parameters) =>
            {
                Require(method == "chat.submitStatus" && parameters["clientMessageId"]?.GetValue<string>() == expected.ToString()
                    && store.OutboxRows(binding).Single().State == DesktopOutbox.State.Ambiguous);
                requests++;
                return new(new JsonObject { ["clientMessageId"] = expected.ToString(), ["state"] = "notFound" });
            });
        Require(requests == 2 && store.OutboxRows(binding).Single().State == DesktopOutbox.State.Ambiguous);
    }

    private static void Require(bool ok)
    {
        if (!ok) throw new InvalidOperationException("Unexpected outbox transition or wire call");
    }
}
