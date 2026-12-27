using System.Text.Json;
using Xunit;

namespace Metiq.Tests;

public sealed class MemorySyncTests
{
    private static JsonElement Frame(object value) => JsonSerializer.SerializeToElement(value);
    private static void UnexpectedApproval(Uri _) => throw new InvalidOperationException();

    [Fact]
    public void MemoryPairingShowsCodeBeforeTransfer()
    {
        var model = new MemorySyncCeremony();
        Assert.True(model.Begin("pair"));
        Assert.Null(model.Confirm(true, "test secret"));
        model.Receive(Frame(new { id = "other", kind = "pair", state = "compare", code = "999999" }), UnexpectedApproval);
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "compare", code = "001234", ignoredOffers = 1 }), UnexpectedApproval);
        Assert.Null(model.Code);
        model.Started(Frame(new { pairingId = "ours", uri = "nostrpair://example" }), UnexpectedApproval);
        Assert.Equal("001234", model.Code);
        Assert.Equal(1, model.IgnoredOffers);
        Assert.Equal("nostrpair://example", model.Invitation);
        Assert.Null(model.Confirm(true, ""));
        var request = Frame(model.Confirm(true, "test secret")!);
        Assert.Equal("test secret", request.GetProperty("passphrase").GetString());
        Assert.Null(model.Code);
        Assert.Null(model.Confirm(true, "test secret"));
        Assert.DoesNotContain("test secret", JsonSerializer.Serialize(model));
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "transferring" }), UnexpectedApproval);
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "complete" }), UnexpectedApproval);
        Assert.False(model.Active);
    }

    [Theory]
    [InlineData("codes_do_not_match")]
    [InlineData("code_mismatch")]
    public void MemoryPairingAbortsOnMismatch(string reason)
    {
        var model = new MemorySyncCeremony();
        model.Begin("pair");
        model.Started(Frame(new { pairingId = "ours" }), UnexpectedApproval);
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "compare", code = "000001" }), UnexpectedApproval);
        var request = Frame(model.Confirm(false, "must not leave the field")!);
        Assert.False(request.GetProperty("matches").GetBoolean());
        Assert.Equal("", request.GetProperty("passphrase").GetString());
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "failed", reason }), UnexpectedApproval);
        Assert.False(model.Active);
        Assert.Equal("The codes did not match. The copy ended.", model.Message);
        model.Receive(Frame(new { id = "ours", kind = "pair", state = "compare", code = "123456" }), UnexpectedApproval);
        Assert.Null(model.Code);
    }
}
