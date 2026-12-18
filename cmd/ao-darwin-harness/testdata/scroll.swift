// WebKit can report identical DOM offsets while its UI process displays
// different positions. Inspect the two scroll containers in the same layer
// tree, independent of frame rate and without capturing the user's screen.
import AppKit
import WebKit

let script = String(decoding: FileHandle.standardInput.readDataToEndOfFile(), as: UTF8.self)
let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let rect = NSRect(x: 0, y: 0, width: 480, height: 320)
let window = NSWindow(contentRect: rect, styleMask: .borderless, backing: .buffered, defer: false)
window.alphaValue = 0
window.ignoresMouseEvents = true
let config = WKWebViewConfiguration()
config.websiteDataStore = .nonPersistent()
let web = WKWebView(frame: rect, configuration: config)
window.contentView = web
window.orderFrontRegardless()

// Send directly to this web view. No global input or accessibility permission.
func wheel(_ pixels: Int32, phase: Int64 = 0, momentum: Int64 = 0) {
    let event = CGEvent(scrollWheelEvent2Source: nil, units: .pixel, wheelCount: 1,
                        wheel1: pixels, wheel2: 0, wheel3: 0)!
    event.setIntegerValueField(.scrollWheelEventIsContinuous, value: 1)
    event.setIntegerValueField(.scrollWheelEventScrollPhase, value: phase)
    event.setIntegerValueField(.scrollWheelEventMomentumPhase, value: momentum)
    event.location = CGPoint(x: 310, y: NSScreen.screens[0].frame.height - 160)
    web.scrollWheel(with: NSEvent(cgEvent: event)!)
}

// Hold the web content thread at the write without spinning or delaying AppKit.
final class Swipe: NSObject, WKUIDelegate {
    var finished = 0
    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
        wheel(100, phase: 1)
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.02) { wheel(120, phase: 2) }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.04) { wheel(0, phase: 4) }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.06) { wheel(80, momentum: 1) }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.09) { completionHandler() }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.12) { wheel(40, momentum: 2) }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.16) {
            wheel(0, momentum: 3)
            self.finished += 1
        }
    }
}
let swipe = Swipe()
web.uiDelegate = swipe
web.loadHTMLString("""
    <!doctype html><style>
      body { display:flex }
      section { width:200px; height:240px; overflow:auto; scrollbar-width:none; will-change:scroll-position }
      div { height:9000px; background:repeating-linear-gradient(red,blue 20px) }
    </style>
    <section><div></div></section><section><div></div></section>
    <script>
      window.onerror = message => { document.title = 'error ' + message }
      \(script)
    </script>
    """, baseURL: nil)

var zooms: [CGFloat] = [2, 1.25, 0.9, 0.8]
var zoom: CGFloat?
var destinations: [CGFloat] = []

func offsets(_ layer: CALayer) -> [CGFloat] {
    // The reader's viewport shrinks during the input handoff.
    if layer.bounds.width == (zoom.map { 60 * $0 } ?? 200),
       let position = layer.presentation()?.bounds.minY, position > 0 {
        return [position]
    }
    return (layer.sublayers ?? []).flatMap(offsets)
}

let deadline = CACurrentMediaTime() + 15
var samples = Set<CGFloat>()
func dispatch(_ name: String) {
    web.evaluateJavaScript("window.dispatchEvent(new Event('\(name)'))") { _, error in
        if let error { print(error); exit(1) }
    }
}

func checkZoom() {
    guard let next = zooms.popLast() else { exit(0) }
    zoom = next
    destinations = [100, 900, 100]
    web.pageZoom = next
    dispatch("zoom-seed")
}

var swipeStart: CGFloat?
var verifiedSwipes = 0
var lastTop: CGFloat?
let timer = Timer.scheduledTimer(withTimeInterval: 0.01, repeats: true) { _ in
    let title = web.title ?? ""
    let positions = web.layer.map(offsets) ?? []
    if let zoom, let next = destinations.last {
        if positions == Array(repeating: next * zoom, count: 3) {
            destinations.removeLast()
            if destinations.isEmpty {
                print("WKWebView matched the bottom jump and both scrollbars at \(zoom)x")
                checkZoom()
            } else {
                dispatch("zoom-move")
            }
        }
    } else if let start = swipeStart {
        if let previous = lastTop, positions.count == 2, let top = positions.min() {
            if top > previous {
                print("WKWebView follow reversed upward travel from \(previous) to \(top)")
                exit(1)
            }
            lastTop = top
            if title == "escaped", top == start - 100 {
                print("WKWebView yielded through scroll, resize and delayed wheel at \(top)")
                checkZoom()
            }
        } else if title == "pinned", positions == [start, start] {
            lastTop = start
            wheel(100)
        } else if swipe.finished > verifiedSwipes, let next = Double(title),
                  positions.sorted() == [next - 340, start] {
            verifiedSwipes += 1
            if verifiedSwipes == 1 {
                guard next > start else { print("Missing spring step"); exit(1) }
                print("WKWebView preserved 340 px of swipe and momentum across the in-flight step")
                dispatch("prepend")
            } else if verifiedSwipes == 2 {
                print("WKWebView preserved 340 px of swipe and momentum across a prepend")
                dispatch("index")
            } else {
                print("WKWebView preserved 340 px of swipe and momentum across an index correction")
                dispatch("handoff")
            }
        }
    } else if positions.count == 2 {
        if positions[0] != positions[1] {
            print("WKWebView spring drift: direct and relative layers at \(positions)")
            exit(1)
        }
        samples.insert(positions[0])
        if let end = Double(title), end > 1100, positions[0] == end, samples.count >= 10 {
            print("WKWebView spring matched direct placement at \(samples.count) positions through \(end)")
            swipeStart = end
            dispatch("swipe")
        }
    }
    if title.hasPrefix("error ") || CACurrentMediaTime() >= deadline {
        print("WKWebView scroll incomplete at \(web.pageZoom)x: title=\(title), layers=\(positions), samples=\(samples.count)")
        exit(1)
    }
}
app.run()
