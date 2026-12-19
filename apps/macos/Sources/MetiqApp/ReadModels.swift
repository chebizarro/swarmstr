import Foundation
import MetiqKit

struct Approval: Identifiable, Equatable {
    let id: String
    let expires: Int64
    let decisions: [String]
    let command: String
    let session: String?
    let host: String?
    let directory: String?
    let warnings: [String]

    init?(_ row: JSONValue) {
        guard row["status"]?.string == "pending", let id = row["id"]?.string, !id.isEmpty,
              let expires = row["expiresAtMs"]?.integer, let options = row["allowedDecisions"]?.array,
              !options.isEmpty, options.allSatisfy({ $0.string?.isEmpty == false }),
              let command = row["command"]?.string, !wireTrim(command).isEmpty else { return nil }
        self.id = id
        self.expires = expires
        decisions = options.compactMap(\.string).reduce(into: []) { if !$0.contains($1) { $0.append($1) } }
        self.command = command
        session = row["sessionKey"]?.string
        host = row["host"]?.string
        directory = row["canonical_cwd"]?.string ?? row["cwd"]?.string
        warnings = row["analysis_warnings"]?.array?.compactMap(\.string) ?? []
    }
}

struct QuestionRequest: Identifiable, Equatable {
    struct Prompt: Identifiable, Decodable, Equatable {
        struct Option: Decodable, Equatable { let label: String; let description: String? }
        let questionId: String
        let header: String
        let question: String
        let options: [Option]?
        let multiSelect: Bool?
        let isSecret: Bool?
        let isOther: Bool?
        var id: String { questionId }
        var labels: [String] { options?.map(\.label) ?? [] }
    }
    let id: String
    let expires: Int64
    let session: String?
    let prompts: [Prompt]

    init?(_ row: JSONValue) {
        guard row["status"]?.string == "pending", let id = row["id"]?.string, !id.isEmpty,
              let expires = row["expiresAtMs"]?.integer, let prompts = try? row["questions"]?.decode([Prompt].self),
              !prompts.isEmpty, Set(prompts.map(\.id)).count == prompts.count else { return nil }
        self.id = id; self.expires = expires; self.prompts = prompts
        session = row["sessionKey"]?.string
    }

    func accepts(_ values: [String: [String]]) -> Bool {
        values.count == prompts.count && prompts.allSatisfy { prompt in
            guard let choices = values[prompt.id], !choices.isEmpty, prompt.multiSelect == true || choices.count == 1 else { return false }
            return choices.allSatisfy {
                !wireTrim($0).isEmpty && (prompt.labels.isEmpty || prompt.isOther == true || prompt.labels.contains($0))
            }
        }
    }
}

func unique<T: Identifiable>(_ rows: [T]) -> [T] {
    var seen = Set<T.ID>()
    return rows.filter { seen.insert($0.id).inserted }
}

func messageText(_ message: JSONValue?) -> String? {
    message?.string ?? message?["content"]?.string ?? message?["text"]?.string ??
        message?["content"]?.array?.compactMap { $0["text"]?.string }.joined(separator: "\n")
}
