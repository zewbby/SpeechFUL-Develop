import 'package:flutter/foundation.dart';

import 'feed_api.dart';
import 'post_api.dart';
import 'post_models.dart';

/// One captured account window. The session owner persists response metadata
/// and rejects stale responses before returning their values to the feed.
abstract interface class FeedReadSession {
  bool get isCurrent;

  /// Bootstrap metadata captured from the last response this session returned,
  /// or null when that response carried no recommendation headers.
  FeedRecommendationHeaders? get recommendationHeaders;
  Future<T> request<T>(
    Future<PostResponse<T>> Function(String sessionToken) send,
  );
  void reportFailure(Object error);
}

abstract interface class FeedPreviewReadSession implements FeedReadSession {
  Future<FeedWindow> requestWindow(
    Future<PostResponse<FeedWindow>> Function(String token) send,
  );
  bool applyWindowPreviews(FeedWindow window);
}

/// Owns home timeline state, pagination, preferences and observed view counts.
/// Publication, storage, sessions and shared interactions have separate owners.
class FeedController extends ChangeNotifier {
  FeedController({
    required this._api,
    required this._available,
    required this._openSession,
    required this._invalidateInteractionReads,
    required this._loadInteractions,
    required this._isPostDeleted,
  });

  final FeedApi? _api;
  final bool Function() _available;
  final Future<FeedReadSession> Function() _openSession;
  final VoidCallback _invalidateInteractionReads;
  final Future<bool> Function(List<String>) _loadInteractions;
  final bool Function(String) _isPostDeleted;
  List<FeedPost> _timeline = [];
  List<FeedPost> _recommended = [];
  bool _recommendedMode = false, _recommendationActive = false;
  String? _recommendationCursor;
  int _recommendationRound = 0;
  final _recommendationReceipts = <String, String>{};
  final _reportedExposures = <String>{};
  Future<void> _exposureWrites = Future.value();
  Set<String> _blockedChannels = {};
  final _postViews = <String, int>{};
  bool _preferencesReady = false, _disposed = false;
  int _epoch = 0, _timelineRequest = 0, _timelineGeneration = 0;
  String? _timelineChannelId,
      _timelineCursor,
      _timelineRefreshCursor,
      _timelineError,
      _preferencesError;
  bool _timelineLoading = false,
      _preferencesSaving = false,
      _timelineLoaded = false;
  Future<void> _preferenceWrites = Future.value();

  bool get supportsFeed => _api != null;
  bool get available => !_disposed && _available();
  bool get feedPreferencesReady => _preferencesReady;
  int get timelineGeneration => _timelineGeneration;
  String? get timelineChannelId => _timelineChannelId;

  /// True only while the displayed cross-channel rows come from a committed
  /// recommendation round. A round that is off or unavailable falls back to
  /// the chronological page and reports false here.
  bool get timelineRecommended => _recommendationActive;
  String? get timelineCursor =>
      _recommendationActive ? _recommendationCursor : _timelineCursor;
  String? get timelineError => _timelineError;
  String? get preferencesError => _preferencesError;
  bool get timelineLoading => _timelineLoading;
  bool get preferencesSaving => _preferencesSaving;

  /// Whether at least one page was accepted, so a visibility write knows this
  /// surface was already showing content.
  bool get timelineEverLoaded => _timelineLoaded;

  List<FeedPost> get timelineItems => List.unmodifiable(
    (_recommendationActive ? _recommended : _timeline).where(
      (p) => !_isPostDeleted(p.postId),
    ),
  );
  Set<String> get blockedChannelIds => Set.unmodifiable(_blockedChannels);
  int? postViewCount(String id) => _postViews[id];

  /// The account owner can batch this reset with its other state changes.
  void reset() {
    ++_epoch;
    ++_timelineRequest;
    _timeline = [];
    _clearRecommendation();
    _blockedChannels = {};
    _postViews.clear();
    _preferencesReady = false;
    _timelineLoaded = false;
    _timelineChannelId = _timelineCursor = _timelineError = _preferencesError =
        null;
    _timelineRefreshCursor = null;
    _timelineLoading = _preferencesSaving = false;
    // A new account never waits behind the old account's pending network request.
    _preferenceWrites = Future.value();
    _notify();
  }

  /// A confirmed hide fences the page that started before that write.
  void invalidatePendingRead({bool notify = true}) {
    if (!_timelineLoading) return;
    ++_timelineRequest;
    _timelineLoading = false;
    if (notify) _notify();
  }

  /// A committed visibility write (block/unblock) invalidates every retained
  /// page while keeping the selected channel for the next reload.
  void invalidateVisibility({bool notify = true}) {
    ++_timelineRequest;
    ++_timelineGeneration;
    _timeline = [];
    _clearRecommendation();
    _timelineCursor = null;
    _timelineRefreshCursor = null;
    _timelineError = null;
    _timelineLoading = false;
    if (notify) _notify();
  }

  /// Drops the displayed round and its pending exposure receipts. The desired
  /// tab mode survives so the next cross-channel reload still asks for a round.
  void _clearRecommendation() {
    ++_recommendationRound;
    _recommended = [];
    _recommendationActive = false;
    _recommendationCursor = null;
    _recommendationReceipts.clear();
    _reportedExposures.clear();
  }

  /// Apply an edit to retained rows without letting an older page restore it.
  void applyEditedPost(PostDetail post, {bool notify = true}) {
    ++_timelineRequest;
    _timelineLoading = false;
    _timeline = [
      for (final old in _timeline)
        old.postId == post.postId ? _editedFeedPost(old, post) : old,
    ];
    _recommended = [
      for (final old in _recommended)
        old.postId == post.postId ? _editedFeedPost(old, post) : old,
    ];
    if (notify) _notify();
  }

  static FeedPost _editedFeedPost(FeedPost old, PostDetail post) => FeedPost(
    postId: post.postId,
    channelId: post.channelId,
    title: post.title,
    author: post.author,
    publishedAt: post.publishedAt,
    body: post.body,
    tags: post.tags,
    viewCount: old.viewCount,
    imageCount: post.imageCount,
  );

  /// Refresh the current public projection of rows already on screen after
  /// identity metadata changes. The server list stays authoritative; reading
  /// order, pagination and the local view count are preserved.
  Future<void> refreshDisplayedProjections() async {
    if (!supportsFeed || !available || _timeline.isEmpty) return;
    final epoch = _epoch;
    final generation = _timelineGeneration;
    final channelId = _timelineChannelId;
    final wantedPosts = _timeline
        .where((post) => !_isPostDeleted(post.postId))
        .toList();
    if (wantedPosts.isEmpty) return;
    final wanted = wantedPosts.map((post) => post.postId).toSet();
    // Pages are newest-first, so the scan can stop once it passes the oldest
    // displayed row. A fixed page count would miss rows after enough new posts
    // shifted every page boundary.
    final oldestWanted = wantedPosts
        .map((post) => post.publishedAt)
        .reduce((a, b) => a.isBefore(b) ? a : b);
    FeedReadSession? a;
    final seenCursors = <String>{};
    try {
      a = await _openSession();
      if (!available ||
          epoch != _epoch ||
          generation != _timelineGeneration ||
          channelId != _timelineChannelId ||
          !a.isCurrent) {
        return;
      }
      String? cursor;
      while (wanted.isNotEmpty) {
        final page = await a.request(
          (token) => _api!.timeline(
            sessionToken: token,
            channelId: channelId,
            cursor: cursor,
          ),
        );
        if (!available ||
            epoch != _epoch ||
            generation != _timelineGeneration ||
            channelId != _timelineChannelId ||
            !a.isCurrent) {
          return;
        }
        for (final post in page.items) {
          if (wanted.remove(post.postId)) _applyProjection(post);
        }
        final next = page.nextCursor;
        if (next == null || page.items.isEmpty || !seenCursors.add(next)) break;
        if (page.items.any((post) => post.publishedAt.isBefore(oldestWanted))) {
          break;
        }
        cursor = next;
      }
      if (available &&
          epoch == _epoch &&
          generation == _timelineGeneration &&
          channelId == _timelineChannelId) {
        _notify();
      }
    } catch (error) {
      if (available &&
          epoch == _epoch &&
          generation == _timelineGeneration &&
          channelId == _timelineChannelId) {
        a?.reportFailure(error);
      }
    }
  }

  void _applyProjection(FeedPost post) {
    final index = _timeline.indexWhere((old) => old.postId == post.postId);
    if (index < 0) return;
    final old = _timeline[index];
    final known = _postViews[post.postId] ?? 0;
    final listed = post.viewCount > old.viewCount
        ? post.viewCount
        : old.viewCount;
    final views = listed > known ? listed : known;
    _timeline[index] = FeedPost(
      postId: post.postId,
      channelId: post.channelId,
      title: post.title,
      author: post.author,
      publishedAt: post.publishedAt,
      tags: post.tags,
      body: post.body,
      viewCount: views,
      imageCount: post.imageCount,
      imageSizes: post.imageSizes,
    );
    _postViews[post.postId] = views;
  }

  Future<void> loadTimeline({
    String? channelId,
    bool more = false,
    bool? recommended,
    bool recoverMissingInteractions = true,
  }) async {
    if (!supportsFeed || !available || _preferencesSaving) return;
    final recommendationApi = _api is RecommendationFeedApi
        ? _api as RecommendationFeedApi
        : null;
    final desiredMode = recommended ?? _recommendedMode;
    // Only the cross-channel 推荐 scope may carry a recommendation round.
    // Channel scopes and the 最新 tab stay chronological.
    final recommendationMode = more
        ? _recommendationActive
        : desiredMode && channelId == null && recommendationApi != null;
    if (more &&
        (_timelineLoading ||
            channelId != _timelineChannelId ||
            (recommendationMode
                ? _recommendationCursor == null
                : _timelineCursor == null))) {
      return;
    }
    final request = ++_timelineRequest;
    final epoch = _epoch;
    final cursor = more ? _timelineCursor : null;
    var refreshing =
        !more &&
        !recommendationMode &&
        _api is IncrementalFeedApi &&
        _timelineLoaded &&
        channelId == _timelineChannelId &&
        _timelineRefreshCursor != null &&
        _preferencesReady;
    if (!more) {
      _recommendedMode = desiredMode;
      _invalidateInteractionReads();
      if (_timelineChannelId != channelId ||
          !_preferencesReady ||
          _recommendationActive ||
          recommendationMode) {
        _timeline = [];
        _timelineCursor = null;
        _timelineRefreshCursor = null;
        _clearRecommendation();
      }
      _timelineChannelId = channelId;
    }
    _timelineLoading = true;
    _timelineError = null;
    _notify();
    FeedReadSession? a;
    var timelineRead = false;
    try {
      a = await _openSession();
      if (epoch != _epoch || request != _timelineRequest) return;
      if (!_preferencesReady || !more) {
        final reconciling = !_preferencesReady;
        final preferences = await a.request(
          (token) => _api!.feedPreferences(sessionToken: token),
        );
        if (request != _timelineRequest) return;
        if (!setEquals(_blockedChannels, preferences.blockedChannelIds)) {
          refreshing = false;
          _timeline = [];
          _timelineCursor = _timelineRefreshCursor = null;
          _clearRecommendation();
        }
        _blockedChannels = preferences.blockedChannelIds;
        _timeline = _timeline
            .where((post) => !_blockedChannels.contains(post.channelId))
            .toList();
        _preferencesReady = true;
        _notify();
        if (reconciling) _preferencesError = null;
      }
      timelineRead = true;
      FeedWindow? window;
      RecommendationPage? round;
      final PostsPage<FeedPost> page;
      if (more && recommendationMode) {
        final roundCursor = _recommendationCursor!;
        final RecommendationPage committed;
        try {
          committed = await a.request(
            (token) => recommendationApi!.recommendationRoundPage(
              sessionToken: token,
              cursor: roundCursor,
            ),
          );
        } on PostFailure catch (error) {
          if (error.kind == PostFailureKind.rejected &&
              error.statusCode == 409 &&
              const {
                'RECOMMENDATION_EXPIRED',
                'RECOMMENDATION_SCOPE_CHANGED',
              }.contains(error.code)) {
            // The fixed round ended without a usable continuation. Keep the
            // delivered rows and stop paging instead of jumping to the top.
            _recommendationCursor = null;
            _recommendationReceipts.clear();
            timelineRead = false;
            return;
          }
          rethrow;
        }
        round = committed;
        page = PostsPage(
          items: committed.items,
          nextCursor: committed.nextCursor,
        );
      } else if (_api case final IncrementalFeedApi incremental) {
        Future<PostResponse<FeedWindow>> send(String token) =>
            incremental.timelineWindow(
              sessionToken: token,
              channelId: channelId,
              cursor: cursor,
              refreshCursor: refreshing ? _timelineRefreshCursor : null,
            );
        final received = more && a is FeedPreviewReadSession
            ? await a.requestWindow(send)
            : await a.request(send);
        window = received;
        page = PostsPage(
          items: received.items,
          nextCursor: received.nextCursor,
        );
      } else {
        page = await a.request(
          (token) => _api!.timeline(
            sessionToken: token,
            channelId: channelId,
            cursor: cursor,
          ),
        );
      }
      if (request != _timelineRequest) return;
      if (!more && recommendationMode && round == null) {
        // The bootstrap window also supplies the fallback rows: only the
        // trusted headers of this committed response may start a round.
        final headers = a.recommendationHeaders;
        if (headers != null && headers.available) {
          round = await _startRecommendation(
            a,
            recommendationApi!,
            headers,
            request: request,
            epoch: epoch,
          );
          if (request != _timelineRequest || epoch != _epoch || !a.isCurrent) {
            return;
          }
          if (round != null) {
            timelineRead = false;
            await _applyRecommendationPage(
              round,
              reset: true,
              session: a,
              request: request,
            );
            return;
          }
        }
      }
      timelineRead = false;
      if (request != _timelineRequest) return;
      if (round != null) {
        await _applyRecommendationPage(
          round,
          reset: false,
          session: a,
          request: request,
        );
        return;
      }
      if (page.items.any(
        (p) =>
            _blockedChannels.contains(p.channelId) ||
            channelId != null && p.channelId != channelId,
      )) {
        throw const PostFailure(kind: PostFailureKind.invalidResponse);
      }
      final ids = (more || refreshing ? _timeline : <FeedPost>[])
          .map((p) => p.postId)
          .toSet();
      final incoming = page.items
          .where((p) => !_isPostDeleted(p.postId) && ids.add(p.postId))
          .toList();
      if (refreshing) {
        final anchor = window?.insertAfter;
        var index = 0;
        if (anchor != null && incoming.isNotEmpty) {
          index = _timeline.indexWhere((p) => p.postId == anchor);
          if (index < 0) {
            _timelineRefreshCursor = null;
            _timelineLoading = false;
            await loadTimeline(channelId: channelId);
            return;
          }
          index++;
        }
        _timeline = [
          ..._timeline.take(index),
          ...incoming,
          ..._timeline.skip(index),
        ];
      } else {
        _timeline = [if (more) ..._timeline, ...incoming];
      }
      for (final post in page.items) {
        final old = _postViews[post.postId] ?? 0;
        _postViews[post.postId] = post.viewCount > old ? post.viewCount : old;
      }
      if (!refreshing) _timelineCursor = page.nextCursor;
      if (window?.refreshCursor != null) {
        _timelineRefreshCursor = window!.refreshCursor;
      }
      _timelineLoaded = true;
      if (!more && !refreshing) _timelineGeneration++;
      final inline =
          more &&
          window != null &&
          a is FeedPreviewReadSession &&
          a.applyWindowPreviews(window);
      _notify();
      final found =
          inline ||
          await _loadInteractions(page.items.map((p) => p.postId).toList());
      if (!found &&
          recoverMissingInteractions &&
          a.isCurrent &&
          request == _timelineRequest) {
        _timelineRefreshCursor = null;
        await loadTimeline(
          channelId: channelId,
          recoverMissingInteractions: false,
        );
      }
    } catch (error) {
      if (epoch != _epoch || request != _timelineRequest) return;
      final normalReadConflict =
          timelineRead &&
          error is PostFailure &&
          error.kind == PostFailureKind.unavailable &&
          error.statusCode == 503 &&
          const {
            'SERVICE_UNAVAILABLE',
            'RANKINGS_UNAVAILABLE',
          }.contains(error.code);
      if (!normalReadConflict) a?.reportFailure(error);
      if (a != null && a.isCurrent) {
        if (error is PostFailure && error.code == 'CURSOR_INVALID') {
          // Never append another scope to the current page or treat this as EOF.
          _timelineCursor = null;
          _timelineRefreshCursor = null;
          _preferencesReady = false;
          _timelineLoading = false;
          await loadTimeline(channelId: channelId);
          return;
        }
        _timelineError = '暂时无法加载帖子，请重试。';
        if (!_preferencesReady) _preferencesError = '暂时无法核对屏蔽设置，请重试。';
      }
    } finally {
      if (epoch == _epoch && request == _timelineRequest) {
        _timelineLoading = false;
        _notify();
      }
    }
  }

  /// Starts a round from one committed bootstrap context. Only an unknown
  /// outcome is replayed, always with the identical intent, so the server can
  /// return the original round instead of committing a second one. A definite
  /// refusal returns null and the caller keeps the chronological page.
  Future<RecommendationPage?> _startRecommendation(
    FeedReadSession session,
    RecommendationFeedApi api,
    FeedRecommendationHeaders headers, {
    required int request,
    required int epoch,
  }) async {
    final context = headers.context;
    final issuedAt = headers.issuedAt;
    if (context == null || issuedAt == null) return null;
    final intent = RecommendationIntent.fresh(
      context: context,
      createdAt: issuedAt,
    );
    for (var attempt = 0; attempt < 3; attempt++) {
      if (epoch != _epoch ||
          request != _timelineRequest ||
          !session.isCurrent) {
        return null;
      }
      try {
        return await session.request(
          (token) =>
              api.startRecommendationRound(sessionToken: token, intent: intent),
        );
      } on PostFailure catch (error) {
        if (error.kind == PostFailureKind.unauthorized) {
          session.reportFailure(error);
          return null;
        }
        final unknown =
            error.kind == PostFailureKind.transport ||
            error.kind == PostFailureKind.invalidResponse;
        if (!unknown || attempt == 2) return null;
      }
    }
    return null;
  }

  /// Installs one committed recommendation page. Each page's feedback receipt
  /// is remembered per delivered post so exposure reports can be grouped by
  /// the page that delivered them.
  Future<void> _applyRecommendationPage(
    RecommendationPage round, {
    required bool reset,
    required FeedReadSession session,
    required int request,
  }) async {
    if (!session.isCurrent || request != _timelineRequest) return;
    final ids = reset ? <String>{} : _recommended.map((p) => p.postId).toSet();
    final incoming = round.items
        .where(
          (p) =>
              !_blockedChannels.contains(p.channelId) &&
              !_isPostDeleted(p.postId) &&
              ids.add(p.postId),
        )
        .toList();
    if (reset) {
      _recommended.clear();
      _recommendationReceipts.clear();
      _reportedExposures.clear();
    }
    _recommended.addAll(incoming);
    final receipt = round.feedbackReceipt;
    if (receipt != null) {
      for (final post in incoming) {
        if (!_reportedExposures.contains(post.postId)) {
          _recommendationReceipts[post.postId] = receipt;
        }
      }
    }
    for (final post in round.items) {
      final old = _postViews[post.postId] ?? 0;
      _postViews[post.postId] = post.viewCount > old ? post.viewCount : old;
    }
    _recommendationActive = true;
    _recommendationCursor = round.nextCursor;
    _timelineLoaded = true;
    if (reset) _timelineGeneration++;
    _notify();
    await _loadInteractions(round.items.map((p) => p.postId).toList());
  }

  /// Reports posts that actually entered the viewport, grouped by the feedback
  /// receipt of the page that delivered them. Batches are serialized, chunked
  /// to the server limit and sent at most once per round; each id is reserved
  /// before the write so repeated frames do not enqueue duplicates.
  Future<void> recordRecommendationExposure(Iterable<String> postIds) {
    final api = _api;
    if (!_recommendationActive || api is! RecommendationFeedApi) {
      return Future.value();
    }
    final recommendationApi = api as RecommendationFeedApi;
    final round = _recommendationRound;
    final pending = <String, List<String>>{};
    for (final postId in postIds) {
      if (_reportedExposures.contains(postId)) continue;
      final receipt = _recommendationReceipts[postId];
      if (receipt == null) continue;
      (pending[receipt] ??= []).add(postId);
    }
    if (pending.isEmpty) return Future.value();
    final batches = <(String, List<String>)>[];
    for (final entry in pending.entries) {
      final ids = entry.value;
      for (var start = 0; start < ids.length; start += 10) {
        final end = start + 10 < ids.length ? start + 10 : ids.length;
        batches.add((entry.key, ids.sublist(start, end)));
      }
    }
    for (final (_, ids) in batches) {
      _reportedExposures.addAll(ids);
    }
    final next = _exposureWrites.then((_) async {
      final a = await _openSession();
      for (final (receipt, ids) in batches) {
        if (round != _recommendationRound || !a.isCurrent) return;
        for (var attempt = 0; ; attempt++) {
          try {
            await a.request(
              (token) => recommendationApi.recordRecommendationExposure(
                sessionToken: token,
                receipt: receipt,
                postIds: ids,
              ),
            );
            break;
          } catch (error) {
            if (round != _recommendationRound) return;
            if (error is PostFailure &&
                error.kind == PostFailureKind.unauthorized) {
              a.reportFailure(error);
              return;
            }
            // Unknown outcomes are replayed with the same receipt and ids;
            // the server treats a repeated batch as idempotent.
            final unknown =
                error is PostFailure &&
                (error.kind == PostFailureKind.transport ||
                    error.kind == PostFailureKind.invalidResponse);
            if (!unknown || attempt == 2) break;
            await Future<void>.delayed(const Duration(milliseconds: 200));
          }
        }
      }
    });
    _exposureWrites = next.catchError((Object _) {});
    return next;
  }

  /// Serialize complete replacements; capture account at enqueue, not execution.
  Future<void> saveBlockedChannels(Set<String> ids) {
    final epoch = _epoch;
    final target = Set<String>.of(ids);
    final next = _preferenceWrites.then(
      (_) => _saveBlockedChannels(target, epoch),
    );
    _preferenceWrites = next.catchError((Object _) {});
    return next;
  }

  Future<void> _saveBlockedChannels(Set<String> target, int epoch) async {
    if (!supportsFeed || !available || epoch != _epoch) return;
    final a = await _openSession();
    if (epoch != _epoch || !a.isCurrent) return;
    _preferencesSaving = true;
    _preferencesError = null;
    ++_timelineRequest;
    _timelineLoading = false;
    _timelineCursor = null;
    _timelineRefreshCursor = null;
    _timeline = [];
    _clearRecommendation();
    _notify();
    try {
      final result = await a.request(
        (token) => _api!.saveFeedPreferences(
          sessionToken: token,
          blockedChannelIds: target,
        ),
      );
      _blockedChannels = result.blockedChannelIds;
      _preferencesReady = true;
    } catch (error) {
      if (!a.isCurrent) return;
      a.reportFailure(error);
      _preferencesReady = false;
      if (!a.isCurrent) return;
      // Even a timeout may have committed. Read before accepting another toggle.
      try {
        final actual = await a.request(
          (token) => _api!.feedPreferences(sessionToken: token),
        );
        _blockedChannels = actual.blockedChannelIds;
        _preferencesReady = true;
        _preferencesError = setEquals(target, _blockedChannels)
            ? null
            : '屏蔽设置未保存，已恢复服务器设置。';
      } catch (readError) {
        a.reportFailure(readError);
        if (a.isCurrent) _preferencesError = '暂时无法核对屏蔽设置，请重试。';
      }
    } finally {
      if (a.isCurrent) {
        _preferencesSaving = false;
        _notify();
      }
    }
    if (a.isCurrent && _preferencesReady) {
      await loadTimeline(channelId: _timelineChannelId);
    } else if (a.isCurrent) {
      _timelineError = '请先重新加载并核对屏蔽设置。';
      _notify();
    }
  }

  /// Called by the detail only after a frame containing the visible body.
  Future<void> registerVisiblePost(String postId) async {
    if (!supportsFeed || !available || _isPostDeleted(postId)) return;
    final a = await _openSession();
    try {
      final result = await a.request(
        (token) => _api!.registerPostView(sessionToken: token, postId: postId),
      );
      if (_isPostDeleted(postId)) return;
      final old = _postViews[postId] ?? 0;
      _postViews[postId] = result.viewCount > old ? result.viewCount : old;
      _notify();
    } catch (error) {
      // Reading remains available when counting fails. No local increment.
      if (error is PostFailure &&
          (error.kind == PostFailureKind.unauthorized ||
              error.kind == PostFailureKind.unavailable)) {
        a.reportFailure(error);
      }
    }
  }

  void _notify() {
    if (!_disposed) notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    ++_epoch;
    ++_timelineRequest;
    super.dispose();
  }
}
