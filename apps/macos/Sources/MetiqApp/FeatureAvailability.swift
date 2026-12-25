import Foundation
import MetiqKit

enum FeatureAvailability: Equatable {
    case available, disconnected, unsupported, denied

    init(_ feature: DesktopContract.Feature, grant: GatewayGrant?) {
        self.init(feature, grant: grant, minimum: DesktopContract.features[feature]?.minimumDaemonBuild)
    }

    init(_ feature: DesktopContract.Feature, grant: GatewayGrant?, minimum: String?) {
        guard let rule = DesktopContract.features[feature] else { self = .unsupported; return }
        if rule.grantPredicate == "local", rule.status == "local" { self = .available; return }
        // A missing minimum is intentionally unsatisfiable for daemon features.
        guard rule.grantPredicate == "operator", let minimum,
              let required = DaemonBuild(minimum) else { self = .unsupported; return }
        guard let grant else { self = .disconnected; return }
        guard let version = grant.serverVersion.flatMap(DaemonBuild.init), version >= required,
              rule.events.allSatisfy({ grant.events.contains($0.rawValue) }),
              rule.methods.allSatisfy({ grant.methods.contains($0.rawValue) }) else { self = .unsupported; return }
        guard grant.role == .operator, rule.allScopes.allSatisfy({ scope in
            grant.scopes.contains(scope) || grant.scopes.contains("operator.admin") ||
                (scope == "operator.read" && grant.scopes.contains("operator.write"))
        }), rule.methods.allSatisfy({ (try? grant.require($0.rawValue)) != nil }) else { self = .denied; return }
        self = .available
    }
}

/// Compare released builds and prereleases by SemVer precedence, not desktop
/// bundle version or a lexical comparison (alpha.9 precedes alpha.11).
private struct DaemonBuild: Comparable {
    let release: [Int]
    let prerelease: [Substring]

    init?(_ text: String) {
        let pattern = /v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?/
        guard let match = text.wholeMatch(of: pattern), let major = Int(match.1),
              let minor = Int(match.2), let patch = Int(match.3) else { return nil }
        release = [major, minor, patch]
        prerelease = match.4?.split(separator: ".") ?? []
        guard !prerelease.contains(where: { $0.count > 1 && $0.first == "0" && $0.allSatisfy(\.isNumber) }) else { return nil }
    }

    static func < (lhs: Self, rhs: Self) -> Bool {
        if lhs.release != rhs.release { return lhs.release.lexicographicallyPrecedes(rhs.release) }
        if lhs.prerelease.isEmpty || rhs.prerelease.isEmpty { return !lhs.prerelease.isEmpty }
        for (left, right) in zip(lhs.prerelease, rhs.prerelease) where left != right {
            let leftNumeric = left.allSatisfy(\.isNumber), rightNumeric = right.allSatisfy(\.isNumber)
            if leftNumeric != rightNumeric { return leftNumeric }
            if leftNumeric && left.count != right.count { return left.count < right.count }
            return left < right
        }
        return lhs.prerelease.count < rhs.prerelease.count
    }
}
