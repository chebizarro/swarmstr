import CoreFoundation
import Foundation
import MetiqKit
import WebKit

/// Only these document messages can cross into native code. The grant is
/// checked on every dispatch, not captured at navigation time.
@MainActor
final class WebComponentBridge: NSObject, WKScriptMessageHandlerWithReply {
    enum Kind { case board, mcp }
    enum Verb {
        case boardAuthorize, boardRead, boardAction, boardEvent
        case initialize, initialized, listTools, callTool, listResources, listTemplates, readResource, updateContext

        var feature: DesktopContract.Feature {
            switch self {
            case .boardAuthorize, .boardRead, .boardAction, .boardEvent: .feature_board_frame
            case .callTool, .updateContext: .feature_mcp_app_interactive
            default: .feature_mcp_app_read
            }
        }
    }
    struct Request {
        let verb: Verb
        let id: Any?
        let params: [String: Any]
    }

    static let channel = "metiqComponent"
    private let kind: Kind
    private let document: URL
    private let authorize: (DesktopContract.Feature) -> Bool
    private let handle: @MainActor (Request) async throws -> Any?
    weak var view: WKWebView?

    init(kind: Kind, document: URL, authorize: @escaping (DesktopContract.Feature) -> Bool,
         handle: @escaping @MainActor (Request) async throws -> Any?) {
        self.kind = kind
        self.document = document
        self.authorize = authorize
        self.handle = handle
    }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) async -> (Any?, String?) {
        guard message.name == Self.channel, let view, message.webView === view, message.frameInfo.isMainFrame,
              message.frameInfo.request.url == document, view.url == document,
              let request = decode(message.body), authorize(request.verb.feature) else {
            return (nil, "Message rejected")
        }
        do { return (try await handle(request) ?? NSNull(), nil) }
        catch { return (nil, "Request failed") }
    }

    private func decode(_ body: Any) -> Request? {
        guard let object = body as? [String: Any], JSONSerialization.isValidJSONObject(object),
              let bytes = try? JSONSerialization.data(withJSONObject: object), bytes.count <= 64 * 1024,
              let method = object["method"] as? String else { return nil }
        let params = object["params"] as? [String: Any] ?? [:]
        if object["params"] != nil && !(object["params"] is [String: Any]) { return nil }
        let id = object["id"]
        let verb: Verb
        switch kind {
        case .board:
            guard Set(object.keys) == ["source", "type", "id", "method", "params"],
                  object["source"] as? String == "metiq-board-widget", object["type"] as? String == "request",
                  let id = id as? String, !id.isEmpty, id.utf8.count <= 128 else { return nil }
            switch method {
            case "prompt.authorize" where params.isEmpty: verb = .boardAuthorize
            case "data.read" where Self.matches(params, required: ["bindingId"], optional: ["params"])
                && Self.text(params["bindingId"]) && Self.object(params["params"]): verb = .boardRead
            case "action" where Self.matches(params, required: ["action"], optional: ["jobId", "params"])
                && Self.text(params["action"]) && Self.object(params["params"])
                && (params["jobId"] == nil || Self.text(params["jobId"])): verb = .boardAction
            case "event" where Set(params.keys) == ["payload"]: verb = .boardEvent
            default: return nil
            }
        case .mcp:
            guard Set(object.keys).isSubset(of: ["jsonrpc", "id", "method", "params"]),
                  object["jsonrpc"] as? String == "2.0" else { return nil }
            if method == "ui/notifications/initialized" {
                guard id == nil, params.isEmpty else { return nil }
                return Request(verb: .initialized, id: nil, params: params)
            }
            guard Self.text(id) || (id as? NSNumber).map({ CFGetTypeID($0) != CFBooleanGetTypeID()
                && abs($0.doubleValue) <= 9_007_199_254_740_991 && $0.doubleValue.rounded() == $0.doubleValue }) == true else { return nil }
            switch method {
            case "ui/initialize" where Set(params.keys) == ["appInfo", "appCapabilities", "protocolVersion"]
                && Self.text(params["protocolVersion"]) && params["appCapabilities"] is [String: Any]:
                guard let info = params["appInfo"] as? [String: Any], Set(info.keys) == ["name", "version"],
                      Self.text(info["name"]), Self.text(info["version"]) else { return nil }
                verb = .initialize
            case "tools/list" where Self.listParams(params): verb = .listTools
            case "resources/list" where Self.listParams(params): verb = .listResources
            case "resources/templates/list" where Self.listParams(params): verb = .listTemplates
            case "resources/read" where Set(params.keys) == ["uri"] && Self.text(params["uri"]): verb = .readResource
            case "tools/call" where Self.matches(params, required: ["name"], optional: ["arguments"])
                && Self.text(params["name"]) && Self.object(params["arguments"]): verb = .callTool
            case "ui/update-model-context" where !params.isEmpty && Set(params.keys).isSubset(of: ["content", "structuredContent"])
                && (params["content"] == nil || params["content"] is [[String: Any]])
                && Self.object(params["structuredContent"]): verb = .updateContext
            default: return nil
            }
        }
        return Request(verb: verb, id: id, params: params)
    }

    private static func listParams(_ params: [String: Any]) -> Bool {
        params.isEmpty || (Set(params.keys) == ["cursor"] && text(params["cursor"]))
    }

    private static func matches(_ params: [String: Any], required: Set<String>, optional: Set<String>) -> Bool {
        required.isSubset(of: params.keys) && Set(params.keys).isSubset(of: required.union(optional))
    }
    private static func text(_ value: Any?) -> Bool {
        (value as? String).map { !$0.isEmpty && $0.utf8.count <= 4096 } ?? false
    }
    private static func object(_ value: Any?) -> Bool { value == nil || value is [String: Any] }
}
