import MetiqKit
import SwiftUI

struct BoardHTMLDocument: View {
    let context: DaemonContext
    let widget: JSONValue
    @State private var host: WebComponentHost?
    @State private var failed = false

    var body: some View {
        Group {
            if let host { IsolatedDocumentView(host: host).frame(minHeight: 240).accessibilityLabel("Board widget") }
            else if failed { Text("HTML widget is unavailable.") }
            else { ProgressView() }
        }.task(id: context.fence) {
            host = nil
            failed = false
            guard let fence = context.fence, let ticket = widget["viewTicket"]?.string,
                  let path = widget["frameUrl"]?.string, let frame = Self.frame(path, ticket: ticket, endpoint: context.profile.endpoint) else {
                failed = true
                return
            }
            let revision = context.boardRevision
            let origins = widget["grantState"]?.string == "granted" ?
                (widget["declared"]?["netOrigins"]?.array ?? []).compactMap { $0.string.flatMap { URL(string: $0) } } : []
            let next = try? await WebComponentHost.makeScripted(.board(frame), grantedOrigins: origins,
                authorize: { feature in
                    context.fence == fence && context.boardRevision == revision && context.availability(feature) == .available
                }) { request in
                    guard let id = request.id as? String, context.fence == fence, context.boardRevision == revision else { return nil }
                    let method: DesktopContract.Method
                    switch request.verb {
                    case .boardAuthorize: method = .method_board_prompt_authorize
                    case .boardRead: method = .method_board_data_read
                    case .boardAction: method = .method_board_action
                    case .boardEvent: method = .method_board_event
                    default: return nil
                    }
                    var response: [String: Any] = ["source": "metiq-board-host", "type": "response", "id": id]
                    do {
                        var params = try JSONDecoder().decode([String: JSONValue].self,
                            from: JSONSerialization.data(withJSONObject: request.params))
                        params["ticket"] = .string(ticket)
                        let reply = try await context.surfaceCall(.init(.feature_board_frame, method), params: params, fence: fence)
                        response["ok"] = true
                        response["result"] = try JSONSerialization.jsonObject(with: JSONEncoder().encode(reply), options: .fragmentsAllowed)
                    } catch {
                        response["ok"] = false
                        response["error"] = "Request failed"
                    }
                    return context.fence == fence && context.boardRevision == revision ? response : nil
                }
            guard !Task.isCancelled, context.fence == fence, context.boardRevision == revision else { return }
            host = next
            failed = next == nil
        }.onDisappear { host = nil }
    }

    static func frame(_ path: String, ticket: String, endpoint: String) -> URL? {
        guard !ticket.isEmpty, var base = URLComponents(string: endpoint), base.host != nil,
              base.user == nil, base.password == nil,
              let relative = URLComponents(string: path), relative.scheme == nil, relative.host == nil,
              relative.fragment == nil, relative.percentEncodedPath.hasPrefix("/__metiq__/board/"),
              relative.queryItems == [URLQueryItem(name: "bt", value: ticket)] else { return nil }
        switch base.scheme {
        case "ws", "http": base.scheme = "http"
        case "wss", "https": base.scheme = "https"
        default: return nil
        }
        base.percentEncodedPath = relative.percentEncodedPath
        base.percentEncodedQuery = relative.percentEncodedQuery
        base.fragment = nil
        return base.url
    }
}
