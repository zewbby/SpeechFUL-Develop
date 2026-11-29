import 'dart:async';

import 'package:flutter/material.dart';

import '../design_system/telegram_theme.dart';
import '../localization/app_localizations.dart';
import '../navigation/feed_chrome.dart';

/// The current pull determines whether releasing refreshes. A pull owns its
/// entire pointer sequence, including reversal, independently of reading chrome.
class FeedRefresh extends StatefulWidget {
  const FeedRefresh({
    super.key,
    required this.chrome,
    required this.onRefresh,
    required this.builder,
    this.enabled = true,
  });
  final FeedChromeController chrome;
  final Future<void> Function() onRefresh;
  final bool enabled;
  final Widget Function(BuildContext, double pull, bool refreshing) builder;

  @override
  State<FeedRefresh> createState() => _FeedRefreshState();
}

class _FeedRefreshState extends State<FeedRefresh>
    with SingleTickerProviderStateMixin {
  late final _stretch = AnimationController(
    vsync: this,
    upperBound: 112,
    duration: const Duration(milliseconds: 320),
  );
  static const _triggerDistance = 128.0;
  int? _pointer;
  double _distance = 0;
  bool _pulling = false;
  bool _refreshing = false;

  void _rebound() {
    _distance = 0;
    _stretch.animateTo(
      0,
      curve: Curves.easeOutCubic,
      duration: MediaQuery.disableAnimationsOf(context)
          ? Duration.zero
          : const Duration(milliseconds: 320),
    );
  }

  void _finish(int pointer, {bool canceled = false}) {
    if (_pointer != pointer) return;
    _pointer = null;
    if (!_pulling) return;
    final refresh =
        !canceled && widget.enabled && _distance >= _triggerDistance;
    _pulling = false;
    _rebound();
    if (refresh) unawaited(_refresh());
  }

  void _pullBy(double delta) {
    // Extra travel beyond the visible stretch must not create invisible debt
    // that the user would have to undo before cancellation becomes possible.
    _distance = (_distance + delta).clamp(0, _stretch.upperBound * 2);
    _stretch.value = (_distance * .5).clamp(0, 112);
    widget.chrome.show();
  }

  Future<void> _refresh() async {
    if (_refreshing || !widget.enabled) return;
    setState(() => _refreshing = true);
    widget.chrome.refreshing(true);
    try {
      await widget.onRefresh();
    } finally {
      if (mounted) {
        widget.chrome.refreshing(false);
        setState(() => _refreshing = false);
      }
    }
  }

  bool _scroll(ScrollNotification notice) {
    if (notice.depth != 0 ||
        notice.metrics.axisDirection != AxisDirection.down) {
      return false;
    }
    if (notice is ScrollStartNotification && notice.dragDetails != null) {
      widget.chrome.beginDrag();
    }
    if (notice is ScrollUpdateNotification && notice.dragDetails != null) {
      final delta = notice.scrollDelta ?? 0;
      if (_pulling) {
        _pullBy(-delta);
      } else {
        widget.chrome.scroll(delta, notice.metrics.pixels);
      }
    }
    if (notice is OverscrollNotification &&
        notice.dragDetails != null &&
        _pointer != null &&
        !_refreshing &&
        widget.enabled) {
      if (!_pulling &&
          notice.metrics.extentBefore == 0 &&
          notice.overscroll < 0) {
        _pulling = true;
        _distance = 0;
        _stretch.stop();
      }
      // Positive overscroll is also reversal on a short or empty list.
      if (_pulling) _pullBy(-notice.overscroll);
    }
    if (notice is ScrollEndNotification) {
      // A fling ending at the top restores chrome, never a bottom bounce.
      if (notice.metrics.pixels <= 0) widget.chrome.show();
    }
    return false;
  }

  @override
  void dispose() {
    _stretch.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) => Listener(
    onPointerDown: (event) => _pointer ??= event.pointer,
    onPointerUp: (event) => _finish(event.pointer),
    onPointerCancel: (event) => _finish(event.pointer, canceled: true),
    child: NotificationListener<ScrollNotification>(
      key: const ValueKey('feed-refresh'),
      onNotification: _scroll,
      child: NotificationListener<OverscrollIndicatorNotification>(
        onNotification: (notice) {
          if (notice.depth == 0 && notice.leading && widget.enabled) {
            notice.disallowIndicator();
          }
          return false;
        },
        child: AnimatedBuilder(
          animation: _stretch,
          builder: (context, _) =>
              widget.builder(context, _stretch.value, _refreshing),
        ),
      ),
    ),
  );
}

class FeedRefreshMark extends StatefulWidget {
  const FeedRefreshMark({super.key, required this.pull, required this.loading});
  final double pull;
  final bool loading;

  @override
  State<FeedRefreshMark> createState() => _FeedRefreshMarkState();
}

class _FeedRefreshMarkState extends State<FeedRefreshMark>
    with SingleTickerProviderStateMixin {
  late final _highlight = AnimationController(
    vsync: this,
    duration: const Duration(milliseconds: 900),
  );
  bool _reducedMotion = false;

  void _updateAnimation() {
    if (widget.loading && !_reducedMotion) {
      if (!_highlight.isAnimating) _highlight.repeat();
    } else {
      _highlight.stop();
      _highlight.value = 0;
    }
  }

  @override
  void didChangeDependencies() {
    super.didChangeDependencies();
    _reducedMotion = MediaQuery.disableAnimationsOf(context);
    _updateAnimation();
  }

  @override
  void didUpdateWidget(FeedRefreshMark oldWidget) {
    super.didUpdateWidget(oldWidget);
    _updateAnimation();
  }

  @override
  void dispose() {
    _highlight.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final palette = HhTelegramPalette.of(context);
    final amount = (widget.pull / 100).clamp(0.0, 1.0);
    final mark = CustomPaint(
      key: const ValueKey('feed-refresh-mark'),
      size: const Size.square(34),
      painter: _FeedRefreshMarkPainter(
        disc: Color.lerp(
          palette.accent,
          palette.surface,
          widget.loading ? 0 : amount * .12,
        )!,
        letter: palette.onAccent,
      ),
    );
    return Semantics(
      label: widget.loading ? hhText(context, '正在刷新帖子') : 'SpeechFUL',
      liveRegion: widget.loading,
      child: ExcludeSemantics(
        child: Transform.scale(
          scale: 1 + amount * .45,
          child: widget.loading && !_reducedMotion
              ? AnimatedBuilder(
                  animation: _highlight,
                  child: mark,
                  builder: (context, child) => ShaderMask(
                    key: const ValueKey('feed-refresh-glyph-highlight'),
                    blendMode: BlendMode.srcATop,
                    shaderCallback: (bounds) {
                      final travel = (_highlight.value - .5) * 1.1;
                      return const LinearGradient(
                        begin: Alignment.topLeft,
                        end: Alignment.bottomRight,
                        colors: [
                          Color(0x00FFFFFF),
                          Color(0x70FFFFFF),
                          Color(0x00FFFFFF),
                        ],
                        stops: [.32, .5, .68],
                      ).createShader(
                        bounds.shift(
                          Offset(bounds.width * travel, bounds.height * travel),
                        ),
                      );
                    },
                    child: child,
                  ),
                )
              : mark,
        ),
      ),
    );
  }
}

class _FeedRefreshMarkPainter extends CustomPainter {
  const _FeedRefreshMarkPainter({required this.disc, required this.letter});

  final Color disc;
  final Color letter;

  // The approved S outline, traced on a 100 by 100 circle.
  static final _outline = Path()
    ..moveTo(73.1, 20.8)
    ..lineTo(67.6, 31.9)
    ..cubicTo(57.5, 30.8, 44.7, 33.1, 44.7, 38.1)
    ..cubicTo(44.7, 47.2, 73.1, 40.5, 73.1, 59)
    ..cubicTo(73.1, 71.4, 62.3, 80.3, 41, 80.3)
    ..cubicTo(34, 80.3, 27.9, 79.2, 24.4, 78.2)
    ..lineTo(30.5, 67.1)
    ..cubicTo(43.4, 69.7, 58.8, 66.8, 58.8, 60.7)
    ..cubicTo(58.8, 52.6, 30.1, 56.6, 30.1, 39.3)
    ..cubicTo(30.1, 26.9, 43.9, 20, 61.9, 20)
    ..cubicTo(65.5, 20, 69.4, 20.3, 73.1, 20.8)
    ..close();

  @override
  void paint(Canvas canvas, Size size) {
    canvas
      ..save()
      ..scale(size.width / 100, size.height / 100)
      ..drawCircle(const Offset(50, 50), 50, Paint()..color = disc)
      ..drawPath(_outline, Paint()..color = letter)
      ..restore();
  }

  @override
  bool shouldRepaint(_FeedRefreshMarkPainter oldDelegate) =>
      disc != oldDelegate.disc || letter != oldDelegate.letter;
}
