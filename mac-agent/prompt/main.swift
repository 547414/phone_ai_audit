import AppKit
import Foundation

struct PromptOption: Decodable {
    let index: Int
    let label: String
    let short_label: String?
    let kind: String?
}

struct PromptInput: Decodable {
    let agent: String?
    let project_name: String?
    let task_title: String?
    let tool_name: String?
    let summary: String?
    let risk_level: String?
    let risk_reasons: [String]?
    let options: [PromptOption]?
    let default_option: Int?
    let timeout_sec: Int?
    let timeout_action: String?
    let slot: Int?
}

struct PromptOutput: Encodable {
    let decision: String
    let reason: String
    let scope: String?
    let decided_by: String
}

final class OptionRowView: NSView {
    let optionIndex: Int
    var onSelect: ((Int) -> Void)?
    private let dotLabel: NSTextField
    private let titleLabel: NSTextField
    private let detailLabel: NSTextField
    private var defaultBadge: NSView?

    init(frame: NSRect, option: PromptOption, isDefault: Bool) {
        self.optionIndex = option.index
        self.dotLabel = NSTextField(labelWithString: "○")
        self.titleLabel = NSTextField(labelWithString: "")
        self.detailLabel = NSTextField(labelWithString: "")
        super.init(frame: frame)

        wantsLayer = true
        layer?.cornerRadius = 8
        layer?.masksToBounds = true
        toolTip = "\(option.index). \(option.label)"

        dotLabel.font = NSFont.systemFont(ofSize: 13, weight: .bold)
        dotLabel.alignment = .center
        dotLabel.frame = NSRect(x: 8, y: (frame.height - 18) / 2, width: 16, height: 18)
        addSubview(dotLabel)

        let shortTitle = (option.short_label ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let heading = shortTitle.isEmpty ? "\(option.index). \(option.label)" : "\(option.index). \(shortTitle)"

        var rightPad: CGFloat = 10
        if isDefault {
            let badgeLbl = NSTextField(labelWithString: "默认·最大权限")
            badgeLbl.font = NSFont.systemFont(ofSize: 9.5, weight: .semibold)
            badgeLbl.textColor = .white
            badgeLbl.sizeToFit()
            let bw = badgeLbl.frame.width + 10
            let bh: CGFloat = 15
            let badge = NSView(frame: NSRect(x: frame.width - bw - 8, y: frame.height - 18, width: bw, height: bh))
            badge.wantsLayer = true
            badge.layer?.cornerRadius = 5
            badge.layer?.backgroundColor = NSColor.systemGreen.withAlphaComponent(0.85).cgColor
            badgeLbl.frame = NSRect(x: 5, y: 1, width: badgeLbl.frame.width, height: 13)
            badge.addSubview(badgeLbl)
            addSubview(badge)
            defaultBadge = badge
            rightPad = bw + 14
        }

        let textX: CGFloat = 28
        let titleW = max(60, frame.width - textX - rightPad)
        titleLabel.stringValue = heading
        titleLabel.font = NSFont.systemFont(ofSize: 12, weight: .semibold)
        titleLabel.textColor = .labelColor
        titleLabel.lineBreakMode = .byTruncatingTail
        titleLabel.frame = NSRect(x: textX, y: frame.height - 19, width: titleW, height: 16)
        addSubview(titleLabel)

        detailLabel.stringValue = option.label
        detailLabel.font = NSFont.monospacedSystemFont(ofSize: 10.5, weight: .regular)
        detailLabel.textColor = .secondaryLabelColor
        detailLabel.lineBreakMode = .byTruncatingTail
        detailLabel.frame = NSRect(x: textX, y: 4, width: max(60, frame.width - textX - 10), height: 14)
        addSubview(detailLabel)

        setSelected(false)
    }

    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    func setSelected(_ selected: Bool) {
        if selected {
            dotLabel.stringValue = "●"
            dotLabel.textColor = .systemGreen
            layer?.backgroundColor = NSColor.systemGreen.withAlphaComponent(0.14).cgColor
            layer?.borderWidth = 1.25
            layer?.borderColor = NSColor.systemGreen.withAlphaComponent(0.8).cgColor
        } else {
            dotLabel.stringValue = "○"
            dotLabel.textColor = .tertiaryLabelColor
            layer?.backgroundColor = NSColor.textBackgroundColor.withAlphaComponent(0.35).cgColor
            layer?.borderWidth = 0.5
            layer?.borderColor = NSColor.separatorColor.withAlphaComponent(0.55).cgColor
        }
    }

    override func mouseDown(with event: NSEvent) {
        onSelect?(optionIndex)
    }
}

final class FloatingApprovalPanel: NSPanel {
    weak var trackedTextField: NSTextField?
    var onBlurTextField: (() -> Void)?
    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }

    override func sendEvent(_ event: NSEvent) {
        if event.type == .leftMouseDown || event.type == .rightMouseDown {
            if let tf = trackedTextField {
                let pt = tf.convert(event.locationInWindow, from: nil)
                if !tf.bounds.contains(pt) {
                    let isEditing = (self.firstResponder === tf.currentEditor() || self.firstResponder === tf)
                    let hitView = self.contentView?.hitTest(event.locationInWindow)
                    let isActionButton = (hitView is NSButton) || (hitView?.superview is NSButton)
                        || (hitView is OptionRowView) || (hitView?.superview is OptionRowView)
                    if isEditing {
                        self.makeFirstResponder(nil)
                    }
                    if !isActionButton {
                        onBlurTextField?()
                    }
                }
            }
        }
        super.sendEvent(event)
    }
}

final class PauseAwareTextField: NSTextField {
    var onFocusBegin: (() -> Void)?

    override func becomeFirstResponder() -> Bool {
        let ok = super.becomeFirstResponder()
        if ok {
            onFocusBegin?()
        }
        return ok
    }

    override func mouseDown(with event: NSEvent) {
        self.window?.makeKey()
        onFocusBegin?()
        super.mouseDown(with: event)
    }
}

final class PromptController: NSObject, NSTextFieldDelegate, NSWindowDelegate {
    private let input: PromptInput
    private let allowOptions: [PromptOption]
    private let defaultOptionIndex: Int
    private var selectedOptionIndex: Int
    private var optionRowViews: [OptionRowView] = []
    private var allowBtn: NSButton!
    private var panel: FloatingApprovalPanel!
    private var reasonField: PauseAwareTextField!
    private var timerLabel: NSTextField!
    private var remainingSec: Int
    private var countdownTimer: Timer?
    private var sigUsr1Source: DispatchSourceSignal?
    private var sigUsr2Source: DispatchSourceSignal?
    private var globalClickMonitor: Any?
    private var localKeyMonitor: Any?
    private var paused = false
    private var finished = false

    init(input: PromptInput) {
        self.input = input
        self.remainingSec = max(1, input.timeout_sec ?? 30)
        let filtered = (input.options ?? []).filter { ($0.kind ?? "").lowercased() != "deny" && $0.index > 0 }
        self.allowOptions = filtered
        let defIdx = PromptController.resolveDefaultOption(options: filtered, hint: input.default_option ?? 0)
        self.defaultOptionIndex = defIdx
        self.selectedOptionIndex = defIdx
        super.init()
    }

    private static func permissionRank(_ kind: String?) -> Int {
        switch (kind ?? "").lowercased() {
        case "persist": return 3
        case "session": return 2
        case "allow", "once": return 1
        default: return 0
        }
    }

    private static func resolveDefaultOption(options: [PromptOption], hint: Int) -> Int {
        if hint > 0, options.contains(where: { $0.index == hint }) {
            return hint
        }
        var bestIdx = 0
        var bestRank = -1
        for o in options {
            let r = permissionRank(o.kind)
            if r > bestRank || (r == bestRank && o.index > bestIdx) {
                bestRank = r
                bestIdx = o.index
            }
        }
        return bestIdx
    }

    private var hasMultiOptions: Bool {
        allowOptions.count >= 2
    }

    private var currentScope: String? {
        if selectedOptionIndex > 0 {
            return "opt:\(selectedOptionIndex)"
        }
        return nil
    }

    private var selectedOption: PromptOption? {
        allowOptions.first(where: { $0.index == selectedOptionIndex })
    }

    private var timeoutAction: String {
        (input.timeout_action ?? "approve").lowercased()
    }

    private var autoApproveOnTimeout: Bool {
        timeoutAction == "approve"
    }

    private func allowButtonTitle() -> String {
        if hasMultiOptions, let opt = selectedOption {
            switch (opt.kind ?? "").lowercased() {
            case "persist":
                return "允许·永久(\(opt.index))"
            case "session":
                return "允许·会话(\(opt.index))"
            case "once":
                return "允许·单次(\(opt.index))"
            default:
                return "允许(第\(opt.index)项)"
            }
        }
        return isHighRisk ? "确认允许" : "允许"
    }

    private func formatCountdown(_ sec: Int) -> String {
        if autoApproveOnTimeout {
            if hasMultiOptions && selectedOptionIndex > 0 {
                return "\(sec)s 自动第\(selectedOptionIndex)项"
            }
            return "\(sec)s 自动允许"
        }
        return "\(sec)s"
    }

    private func countdownColor(_ sec: Int) -> NSColor {
        if autoApproveOnTimeout {
            return sec <= 10 ? .systemOrange : .systemGreen
        }
        if sec <= 10 || isHighRisk {
            return .systemRed
        }
        return .secondaryLabelColor
    }

    func show() {
        let width: CGFloat = hasMultiOptions ? 436 : 400
        let hasTaskTitle = !(input.task_title ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        let hasReasons = !(input.risk_reasons ?? []).isEmpty
        let optionRowH: CGFloat = 38
        let optionGap: CGFloat = 5
        let optionsBlockH: CGFloat = hasMultiOptions
            ? (18 + CGFloat(allowOptions.count) * optionRowH + CGFloat(max(0, allowOptions.count - 1)) * optionGap + 8)
            : 0

        var height: CGFloat = 228 + optionsBlockH
        if hasTaskTitle { height += 20 }
        if hasReasons { height += 22 }

        let screen = screenWithCursor() ?? NSScreen.main ?? NSScreen.screens.first
        let vf = screen?.visibleFrame ?? NSRect(x: 0, y: 0, width: 1280, height: 800)
        let slot = max(0, (input.slot ?? 0) % 4)
        let margin: CGFloat = 18
        let gap: CGFloat = 12
        let x = vf.maxX - width - margin
        let y = max(vf.minY + margin, vf.maxY - height - margin - CGFloat(slot) * (height + gap))

        panel = FloatingApprovalPanel(
            contentRect: NSRect(x: x, y: y, width: width, height: height),
            styleMask: [.borderless, .nonactivatingPanel],
            backing: .buffered,
            defer: false
        )
        panel.level = .floating
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = true
        panel.isMovableByWindowBackground = true
        panel.becomesKeyOnlyIfNeeded = true
        panel.hidesOnDeactivate = false
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]

        let root = NSVisualEffectView(frame: NSRect(x: 0, y: 0, width: width, height: height))
        root.material = .popover
        root.blendingMode = .behindWindow
        root.state = .active
        root.wantsLayer = true
        root.layer?.cornerRadius = 14
        root.layer?.masksToBounds = true
        root.layer?.borderWidth = isHighRisk ? 1.5 : 0.75
        root.layer?.borderColor = (isHighRisk ? NSColor.systemRed.withAlphaComponent(0.75) : NSColor.separatorColor.withAlphaComponent(0.6)).cgColor

        panel.contentView = root
        panel.delegate = self
        buildLayout(
            in: root,
            width: width,
            height: height,
            hasTaskTitle: hasTaskTitle,
            hasReasons: hasReasons,
            optionRowH: optionRowH,
            optionGap: optionGap
        )
        panel.trackedTextField = reasonField
        panel.onBlurTextField = { [weak self] in
            self?.setPaused(false, notifyParent: true)
        }

        panel.orderFrontRegardless()
        playSubtleSound()
        installPauseSignals()
        if hasMultiOptions {
            localKeyMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
                guard let self = self, !self.finished else { return event }
                let isEditingReason = (self.panel.firstResponder === self.reasonField?.currentEditor() || self.panel.firstResponder === self.reasonField)
                if !isEditingReason, let chars = event.charactersIgnoringModifiers, let num = Int(chars), self.allowOptions.contains(where: { $0.index == num }) {
                    self.selectOption(num)
                    return nil
                }
                return event
            }
        }
        globalClickMonitor = NSEvent.addGlobalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown]) { [weak self] _ in
            guard let self = self, !self.finished else { return }
            DispatchQueue.main.async {
                if self.panel.firstResponder === self.reasonField?.currentEditor() || self.panel.firstResponder === self.reasonField {
                    self.panel.makeFirstResponder(nil)
                }
                if self.paused {
                    self.setPaused(false, notifyParent: true)
                }
            }
        }

        countdownTimer = Timer.scheduledTimer(withTimeInterval: 1.0, repeats: true) { [weak self] _ in
            guard let self = self else { return }
            if self.paused {
                return
            }
            self.remainingSec -= 1
            if self.remainingSec <= 0 {
                switch self.timeoutAction {
                case "approve":
                    self.finish(decision: "approved", reason: "审批超时，系统自动确认允许", scope: self.currentScope, decidedBy: "system_timeout")
                case "deny":
                    self.finish(decision: "denied", reason: "审批超时，系统自动拒绝", scope: nil, decidedBy: "system_timeout")
                default:
                    self.finish(decision: "fallback", reason: "审批超时，已退回电脑端处理", scope: nil, decidedBy: "system_timeout")
                }
                return
            }
            self.timerLabel.stringValue = self.formatCountdown(self.remainingSec)
            self.timerLabel.textColor = self.countdownColor(self.remainingSec)
        }
    }

    private func selectOption(_ index: Int) {
        guard allowOptions.contains(where: { $0.index == index }) else { return }
        selectedOptionIndex = index
        for row in optionRowViews {
            row.setSelected(row.optionIndex == index)
        }
        updateAllowButtonTitle()
        if !paused {
            timerLabel.stringValue = formatCountdown(remainingSec)
        }
    }

    private func updateAllowButtonTitle() {
        guard let btn = allowBtn else { return }
        btn.attributedTitle = NSAttributedString(
            string: allowButtonTitle(),
            attributes: [
                .foregroundColor: NSColor.white,
                .font: NSFont.systemFont(ofSize: 12.5, weight: .semibold)
            ]
        )
    }

    private func installPauseSignals() {
        signal(SIGUSR1, SIG_IGN)
        let s1 = DispatchSource.makeSignalSource(signal: SIGUSR1, queue: .main)
        s1.setEventHandler { [weak self] in
            self?.setPaused(true, notifyParent: false)
        }
        s1.resume()
        sigUsr1Source = s1

        signal(SIGUSR2, SIG_IGN)
        let s2 = DispatchSource.makeSignalSource(signal: SIGUSR2, queue: .main)
        s2.setEventHandler { [weak self] in
            self?.setPaused(false, notifyParent: false)
        }
        s2.resume()
        sigUsr2Source = s2
    }

    private func setPaused(_ shouldPause: Bool, notifyParent: Bool) {
        guard !finished else { return }
        if paused == shouldPause {
            return
        }
        paused = shouldPause
        if paused {
            timerLabel.stringValue = "已暂停 (\(remainingSec)s)"
            timerLabel.textColor = .systemBlue
        } else {
            timerLabel.stringValue = formatCountdown(remainingSec)
            timerLabel.textColor = countdownColor(remainingSec)
        }
        if notifyParent {
            let ev = paused
                ? "{\"event\":\"pause\",\"remaining_sec\":\(remainingSec)}\n"
                : "{\"event\":\"resume\",\"remaining_sec\":\(remainingSec)}\n"
            if let data = ev.data(using: .utf8) {
                FileHandle.standardOutput.write(data)
            }
        }
    }

    func windowDidResignKey(_ notification: Notification) {
        guard !finished else { return }
        if panel.firstResponder === reasonField?.currentEditor() || panel.firstResponder === reasonField {
            panel.makeFirstResponder(nil)
        }
        if paused {
            setPaused(false, notifyParent: true)
        }
    }

    private var isHighRisk: Bool {
        (input.risk_level ?? "").lowercased() == "high"
    }

    private func buildLayout(
        in root: NSView,
        width: CGFloat,
        height: CGFloat,
        hasTaskTitle: Bool,
        hasReasons: Bool,
        optionRowH: CGFloat,
        optionGap: CGFloat
    ) {
        let pad: CGFloat = 14
        let innerW = width - pad * 2
        var curY = height - pad

        // 1. Header row (Agent badge + High-Risk badge + Project + Countdown + Close)
        curY -= 22
        var curX = pad

        let agentBadge = makeBadge(text: agentDisplayName(input.agent ?? ""), color: agentColor(input.agent ?? ""))
        agentBadge.frame.origin = NSPoint(x: curX, y: curY + 1)
        root.addSubview(agentBadge)
        curX += agentBadge.frame.width + 6

        if isHighRisk {
            let riskBadge = makeBadge(text: "高危", color: .systemRed)
            riskBadge.frame.origin = NSPoint(x: curX, y: curY + 1)
            root.addSubview(riskBadge)
            curX += riskBadge.frame.width + 6
        }

        let closeBtn = NSButton(title: "✕", target: self, action: #selector(onFallback))
        closeBtn.isBordered = false
        closeBtn.font = NSFont.systemFont(ofSize: 12, weight: .medium)
        closeBtn.contentTintColor = .secondaryLabelColor
        closeBtn.frame = NSRect(x: width - pad - 20, y: curY, width: 20, height: 22)
        root.addSubview(closeBtn)

        let timerW: CGFloat = 118
        timerLabel = NSTextField(labelWithString: formatCountdown(remainingSec))
        timerLabel.font = NSFont.monospacedDigitSystemFont(ofSize: 11.5, weight: .semibold)
        timerLabel.textColor = countdownColor(remainingSec)
        timerLabel.alignment = .right
        timerLabel.frame = NSRect(x: width - pad - 20 - timerW - 4, y: curY + 2, width: timerW, height: 18)
        root.addSubview(timerLabel)

        let project = (input.project_name ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let titleText = project.isEmpty ? "请求权限审批" : "\(project) · 审批"
        let titleLabel = NSTextField(labelWithString: titleText)
        titleLabel.font = NSFont.systemFont(ofSize: 13, weight: .semibold)
        titleLabel.textColor = .labelColor
        titleLabel.lineBreakMode = .byTruncatingTail
        let titleW = max(56, (width - pad - 20 - timerW - 8) - curX)
        titleLabel.frame = NSRect(x: curX, y: curY + 2, width: titleW, height: 18)
        root.addSubview(titleLabel)

        // 2. Optional task title
        if hasTaskTitle {
            curY -= 20
            let taskLabel = NSTextField(labelWithString: (input.task_title ?? "").trimmingCharacters(in: .whitespacesAndNewlines))
            taskLabel.font = NSFont.systemFont(ofSize: 11.5)
            taskLabel.textColor = .secondaryLabelColor
            taskLabel.lineBreakMode = .byTruncatingTail
            taskLabel.frame = NSRect(x: pad, y: curY + 1, width: innerW, height: 16)
            root.addSubview(taskLabel)
        }

        // 3. Monospace scrollable command / summary box
        curY -= 10
        let boxH: CGFloat = 76
        curY -= boxH
        let boxContainer = NSView(frame: NSRect(x: pad, y: curY, width: innerW, height: boxH))
        boxContainer.wantsLayer = true
        boxContainer.layer?.cornerRadius = 9
        boxContainer.layer?.backgroundColor = NSColor.textBackgroundColor.withAlphaComponent(0.55).cgColor
        boxContainer.layer?.borderWidth = 0.5
        boxContainer.layer?.borderColor = NSColor.separatorColor.withAlphaComponent(0.5).cgColor

        let scroll = NSScrollView(frame: NSRect(x: 6, y: 5, width: innerW - 12, height: boxH - 10))
        scroll.drawsBackground = false
        scroll.hasVerticalScroller = true
        scroll.autohidesScrollers = true
        scroll.borderType = .noBorder

        let textView = NSTextView(frame: NSRect(x: 0, y: 0, width: innerW - 16, height: boxH - 10))
        textView.drawsBackground = false
        textView.isEditable = false
        textView.isSelectable = true
        textView.font = NSFont.monospacedSystemFont(ofSize: 12, weight: .regular)
        textView.textColor = .labelColor
        textView.textContainerInset = NSSize(width: 2, height: 2)
        textView.string = (input.summary ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        scroll.documentView = textView
        boxContainer.addSubview(scroll)
        root.addSubview(boxContainer)

        // 4. Optional risk reasons
        if hasReasons {
            curY -= 22
            let reasonsText = "⚠ " + (input.risk_reasons ?? []).joined(separator: " · ")
            let rLabel = NSTextField(labelWithString: reasonsText)
            rLabel.font = NSFont.systemFont(ofSize: 11.5, weight: .medium)
            rLabel.textColor = isHighRisk ? .systemRed : .systemOrange
            rLabel.lineBreakMode = .byTruncatingTail
            rLabel.frame = NSRect(x: pad, y: curY + 2, width: innerW, height: 16)
            root.addSubview(rLabel)
        }

        // 4.5 Selectable AGY authorization options (defaulting to highest permission option)
        if hasMultiOptions {
            curY -= 8
            curY -= 16
            let optHeader = NSTextField(labelWithString: "选择授权选项（默认最大权限，可点击切换）：")
            optHeader.font = NSFont.systemFont(ofSize: 11, weight: .medium)
            optHeader.textColor = .secondaryLabelColor
            optHeader.frame = NSRect(x: pad, y: curY, width: innerW, height: 15)
            root.addSubview(optHeader)

            optionRowViews.removeAll()
            for (idx, opt) in allowOptions.enumerated() {
                if idx > 0 {
                    curY -= optionGap
                } else {
                    curY -= 2
                }
                curY -= optionRowH
                let row = OptionRowView(
                    frame: NSRect(x: pad, y: curY, width: innerW, height: optionRowH),
                    option: opt,
                    isDefault: opt.index == defaultOptionIndex
                )
                row.setSelected(opt.index == selectedOptionIndex)
                row.onSelect = { [weak self] chosen in
                    self?.selectOption(chosen)
                }
                root.addSubview(row)
                optionRowViews.append(row)
            }
        }

        // 5. Optional deny reason input
        curY -= 10
        let inputH: CGFloat = 26
        curY -= inputH
        reasonField = PauseAwareTextField(frame: NSRect(x: pad, y: curY, width: innerW, height: inputH))
        reasonField.placeholderString = "可选：输入拒绝理由（点击输入自动暂停倒计时，回车拒绝）"
        reasonField.font = NSFont.systemFont(ofSize: 12)
        reasonField.isBezeled = true
        reasonField.bezelStyle = .roundedBezel
        reasonField.focusRingType = .none
        reasonField.delegate = self
        reasonField.onFocusBegin = { [weak self] in
            self?.setPaused(true, notifyParent: true)
        }
        root.addSubview(reasonField)

        // 6. Action buttons row: 允许 | 拒绝 | 退回终端
        curY -= 12
        let btnH: CGFloat = 32
        curY -= btnH
        let spacing: CGFloat = 8
        let allowBtnW: CGFloat = hasMultiOptions ? (innerW - spacing * 2) * 0.44 : (innerW - spacing * 2) / 3.0
        let otherBtnW: CGFloat = hasMultiOptions ? (innerW - spacing * 2 - allowBtnW) / 2.0 : allowBtnW

        allowBtn = makeActionButton(
            title: allowButtonTitle(),
            bg: NSColor.systemGreen,
            fg: .white,
            frame: NSRect(x: pad, y: curY, width: allowBtnW, height: btnH),
            action: #selector(onApprove)
        )
        let denyBtn = makeActionButton(
            title: "拒绝",
            bg: NSColor.systemRed,
            fg: .white,
            frame: NSRect(x: pad + allowBtnW + spacing, y: curY, width: otherBtnW, height: btnH),
            action: #selector(onDeny)
        )
        let fbBtn = makeActionButton(
            title: "退回终端",
            bg: NSColor.controlColor,
            fg: .labelColor,
            frame: NSRect(x: pad + allowBtnW + otherBtnW + spacing * 2, y: curY, width: otherBtnW, height: btnH),
            action: #selector(onFallback)
        )

        root.addSubview(allowBtn)
        root.addSubview(denyBtn)
        root.addSubview(fbBtn)
    }

    private func makeBadge(text: String, color: NSColor) -> NSView {
        let label = NSTextField(labelWithString: text)
        label.font = NSFont.systemFont(ofSize: 10.5, weight: .semibold)
        label.textColor = .white
        label.sizeToFit()
        let w = label.frame.width + 12
        let h: CGFloat = 19
        let box = NSView(frame: NSRect(x: 0, y: 0, width: w, height: h))
        box.wantsLayer = true
        box.layer?.cornerRadius = 6
        box.layer?.backgroundColor = color.cgColor
        label.frame = NSRect(x: 6, y: 2, width: label.frame.width, height: 15)
        box.addSubview(label)
        return box
    }

    private func makeActionButton(title: String, bg: NSColor, fg: NSColor, frame: NSRect, action: Selector) -> NSButton {
        let btn = NSButton(frame: frame)
        btn.isBordered = false
        btn.wantsLayer = true
        btn.layer?.cornerRadius = 8
        btn.layer?.backgroundColor = bg.cgColor
        btn.target = self
        btn.action = action
        let attr = NSAttributedString(
            string: title,
            attributes: [
                .foregroundColor: fg,
                .font: NSFont.systemFont(ofSize: 12.5, weight: .semibold)
            ]
        )
        btn.attributedTitle = attr
        return btn
    }

    private func agentDisplayName(_ agent: String) -> String {
        switch agent.lowercased() {
        case "claude": return "Claude Code"
        case "codex": return "Codex"
        case "agy": return "Antigravity"
        default: return agent.isEmpty ? "AI" : agent
        }
    }

    private func agentColor(_ agent: String) -> NSColor {
        switch agent.lowercased() {
        case "claude": return NSColor(calibratedRed: 0.85, green: 0.47, blue: 0.02, alpha: 1.0)
        case "codex": return NSColor(calibratedRed: 0.06, green: 0.68, blue: 0.49, alpha: 1.0)
        case "agy": return NSColor.systemBlue
        default: return NSColor.systemGray
        }
    }

    private func screenWithCursor() -> NSScreen? {
        let loc = NSEvent.mouseLocation
        return NSScreen.screens.first(where: { NSMouseInRect(loc, $0.frame, false) })
    }

    private func playSubtleSound() {
        let name = isHighRisk ? "Basso" : "Tink"
        NSSound(named: NSSound.Name(name))?.play()
    }

    func controlTextDidBeginEditing(_ obj: Notification) {
        setPaused(true, notifyParent: true)
    }

    func controlTextDidChange(_ obj: Notification) {
        if !reasonField.stringValue.isEmpty {
            setPaused(true, notifyParent: true)
        }
    }

    func controlTextDidEndEditing(_ obj: Notification) {
        setPaused(false, notifyParent: true)
    }

    func control(_ control: NSControl, textView: NSTextView, doCommandBy commandSelector: Selector) -> Bool {
        if commandSelector == #selector(NSResponder.insertNewline(_:)) {
            onDeny()
            return true
        }
        if commandSelector == #selector(NSResponder.cancelOperation(_:)) {
            onFallback()
            return true
        }
        return false
    }

    @objc private func onApprove() {
        finish(decision: "approved", reason: "", scope: currentScope, decidedBy: "mac_local")
    }

    @objc private func onDeny() {
        let r = reasonField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        finish(decision: "denied", reason: r, scope: nil, decidedBy: "mac_local")
    }

    @objc private func onFallback() {
        finish(decision: "fallback", reason: "电脑端选择退回终端处理", scope: nil, decidedBy: "mac_local")
    }

    private func finish(decision: String, reason: String, scope: String? = nil, decidedBy: String = "mac_local") {
        guard !finished else { return }
        finished = true
        countdownTimer?.invalidate()
        if let m = localKeyMonitor {
            NSEvent.removeMonitor(m)
            localKeyMonitor = nil
        }
        if let m = globalClickMonitor {
            NSEvent.removeMonitor(m)
            globalClickMonitor = nil
        }
        panel?.orderOut(nil)

        let out = PromptOutput(decision: decision, reason: reason, scope: scope, decided_by: decidedBy)
        if let data = try? JSONEncoder().encode(out), let str = String(data: data, encoding: .utf8) {
            FileHandle.standardOutput.write((str + "\n").data(using: .utf8)!)
        }
        NSApplication.shared.terminate(nil)
    }
}

// Install clean signal handlers so daemon cancellation dismisses the floating window instantaneously.
signal(SIGTERM) { _ in _exit(0) }
signal(SIGINT) { _ in _exit(0) }

let rawInput = FileHandle.standardInput.readDataToEndOfFile()
let parsedInput: PromptInput
if let decoded = try? JSONDecoder().decode(PromptInput.self, from: rawInput) {
    parsedInput = decoded
} else {
    parsedInput = PromptInput(
        agent: "ai",
        project_name: nil,
        task_title: nil,
        tool_name: nil,
        summary: "请求执行操作",
        risk_level: "low",
        risk_reasons: nil,
        options: nil,
        default_option: nil,
        timeout_sec: 30,
        timeout_action: "approve",
        slot: 0
    )
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)

let controller = PromptController(input: parsedInput)
DispatchQueue.main.async {
    controller.show()
}
app.run()
