import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:hnuhole_mobile/src/posts/feed_api.dart';
import 'package:hnuhole_mobile/src/posts/feed_controller.dart';
import 'package:hnuhole_mobile/src/posts/post_api.dart';

import 'feed_ui_test.dart' as feed;
import 'identity_test_support.dart';

const _issuedAt = '2026-10-08T00:00:00Z';
const _createBefore = '2026-10-08T00:10:00Z';
const _context = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA';
const _uuid =
    r'^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$';

String _id(int n) => '00000000-0000-4000-8000-${n.toString().padLeft(12, '0')}';

PostResponse<T> _reply<T>(
  T value, {
  FeedRecommendationHeaders? recommendation,
}) => PostResponse(
  value: value,
  serverTime: feed.at,
  sessionExpiresAt: feed.at.add(const Duration(hours: 1)),
  requestId: 'request-id',
  statusCode: 200,
  recommendation: recommendation,
);

RecommendationPage _round(Iterable<int> ids, {String? next, String? receipt}) =>
    RecommendationPage(
      items: ids.map((n) => feed.post(id: _id(n))).toList(),
      nextCursor: next,
      feedbackReceipt: receipt,
      expiresAt: feed.at.add(const Duration(minutes: 30)),
      feedbackUntil: feed.at.add(const Duration(hours: 72)),
    );

FeedRecommendationHeaders _available() =>
    const FeedRecommendationHeaders.available(
      context: _context,
      issuedAt: _issuedAt,
      createBefore: _createBefore,
    );

class _Api extends feed.FeedTestApi
    implements IncrementalFeedApi, RecommendationFeedApi {
  FeedRecommendationHeaders? recommendation;
  final windows = <({String? channel, String? cursor, String? refresh})>[];
  final intents = <RecommendationIntent>[];
  final pageCursors = <String>[];
  final feedback = <({String receipt, List<String> postIds})>[];
  RecommendationPage? round;
  RecommendationPage? nextRound;
  PostFailure? pageFailure;
  PostFailure? startFailure;
  int startFailures = 0;

  @override
  Future<PostResponse<FeedWindow>> timelineWindow({
    required String sessionToken,
    String? channelId,
    String? cursor,
    String? refreshCursor,
  }) async {
    windows.add((channel: channelId, cursor: cursor, refresh: refreshCursor));
    return _reply(
      FeedWindow(
        items: items
            .where((p) => channelId == null || p.channelId == channelId)
            .toList(),
        nextCursor: null,
        refreshCursor: 'refresh_cursor',
        insertAfter: null,
      ),
      recommendation: recommendation,
    );
  }

  @override
  Future<PostResponse<RecommendationPage>> startRecommendationRound({
    required String sessionToken,
    required RecommendationIntent intent,
  }) async {
    intents.add(intent);
    if (startFailures > 0) {
      startFailures--;
      throw const PostFailure(kind: PostFailureKind.transport);
    }
    if (startFailure case final failure?) throw failure;
    return _reply(round!);
  }

  @override
  Future<PostResponse<RecommendationPage>> recommendationRoundPage({
    required String sessionToken,
    required String cursor,
  }) async {
    pageCursors.add(cursor);
    if (pageFailure case final failure?) {
      pageFailure = null;
      throw failure;
    }
    return _reply(nextRound!);
  }

  @override
  Future<PostResponse<RecommendationAck>> recordRecommendationExposure({
    required String sessionToken,
    required String receipt,
    required List<String> postIds,
  }) async {
    feedback.add((receipt: receipt, postIds: List.of(postIds)));
    return _reply(const RecommendationAck(true));
  }
}

class _Session implements FeedReadSession {
  FeedRecommendationHeaders? _recommendation;
  @override
  bool get isCurrent => true;
  @override
  FeedRecommendationHeaders? get recommendationHeaders => _recommendation;
  @override
  Future<T> request<T>(Future<PostResponse<T>> Function(String) send) async {
    final response = await send('session');
    _recommendation = response.recommendation;
    return response.value;
  }

  @override
  void reportFailure(Object error) {}
}

FeedController _controller(_Api api, _Session session) => FeedController(
  api: api,
  available: () => true,
  openSession: () async => session,
  invalidateInteractionReads: () {},
  loadInteractions: (_) async => true,
  isPostDeleted: (_) => false,
);

void main() {
  test(
    'available bootstrap starts one round and pages with its receipt',
    () async {
      final api = _Api()
        ..recommendation = _available()
        ..round = _round([1, 2], next: 'cursor_2', receipt: 'receipt_1')
        ..nextRound = _round([3], receipt: 'receipt_2');
      final controller = _controller(api, _Session());

      await controller.loadTimeline(recommended: true);

      expect(api.windows.single.channel, isNull);
      expect(api.intents, hasLength(1));
      expect(api.intents.single.context, _context);
      expect(api.intents.single.createdAt, _issuedAt);
      expect(api.intents.single.nonce, matches(RegExp(_uuid)));
      expect(controller.timelineRecommended, isTrue);
      expect(controller.timelineItems.map((p) => p.postId), [_id(1), _id(2)]);
      expect(controller.timelineCursor, 'cursor_2');

      await controller.loadTimeline(more: true);

      expect(api.pageCursors, ['cursor_2']);
      expect(controller.timelineItems.map((p) => p.postId), [
        _id(1),
        _id(2),
        _id(3),
      ]);
      expect(controller.timelineCursor, isNull);
      expect(controller.timelineError, isNull);
    },
  );

  test('exposure batches follow the page that delivered each post', () async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1, 2], next: 'cursor_2', receipt: 'receipt_1')
      ..nextRound = _round([3], receipt: 'receipt_2');
    final controller = _controller(api, _Session());
    await controller.loadTimeline(recommended: true);

    await controller.recordRecommendationExposure([_id(1), _id(2)]);
    expect(api.feedback, hasLength(1));
    expect(api.feedback.single.receipt, 'receipt_1');
    expect(api.feedback.single.postIds, [_id(1), _id(2)]);

    // A repeated frame never resubmits a post already reported this round.
    await controller.recordRecommendationExposure([_id(1)]);
    expect(api.feedback, hasLength(1));

    await controller.loadTimeline(more: true);
    await controller.recordRecommendationExposure([_id(2), _id(3)]);
    expect(api.feedback, hasLength(2));
    expect(api.feedback.last.receipt, 'receipt_2');
    expect(api.feedback.last.postIds, [_id(3)]);
  });

  test('an unknown start outcome replays the identical intent', () async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1], receipt: 'receipt_1')
      ..startFailures = 2;
    final controller = _controller(api, _Session());

    await controller.loadTimeline(recommended: true);

    expect(api.intents, hasLength(3));
    final first = api.intents.first;
    for (final intent in api.intents.skip(1)) {
      expect(intent.nonce, first.nonce);
      expect(intent.createdAt, first.createdAt);
      expect(intent.context, first.context);
    }
    expect(controller.timelineRecommended, isTrue);
    expect(controller.timelineItems.single.postId, _id(1));
  });

  test('a definite start refusal keeps the chronological page', () async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1], receipt: 'receipt_1')
      ..startFailure = const PostFailure(
        kind: PostFailureKind.unavailable,
        statusCode: 503,
        code: 'SERVICE_UNAVAILABLE',
      );
    final controller = _controller(api, _Session());

    await controller.loadTimeline(recommended: true);

    expect(api.intents, hasLength(1));
    expect(controller.timelineRecommended, isFalse);
    expect(controller.timelineItems.map((p) => p.postId), [feed.postId]);
    expect(controller.timelineCursor, isNull);
  });

  test(
    'unavailable or absent headers and channel scopes stay chronological',
    () async {
      final unavailable = _Api()
        ..recommendation = const FeedRecommendationHeaders.unavailable()
        ..round = _round([1], receipt: 'receipt_1');
      final first = _controller(unavailable, _Session());
      await first.loadTimeline(recommended: true);
      expect(unavailable.intents, isEmpty);
      expect(first.timelineRecommended, isFalse);

      final absent = _Api()..round = _round([1], receipt: 'receipt_1');
      final second = _controller(absent, _Session());
      await second.loadTimeline(recommended: true);
      expect(absent.intents, isEmpty);
      expect(second.timelineRecommended, isFalse);

      final channels = _Api()
        ..recommendation = _available()
        ..round = _round([1], receipt: 'receipt_1')
        ..items = [
          feed.post(),
          feed.post(id: _id(9), channel: feed.otherChannelId),
        ];
      final third = _controller(channels, _Session());
      await third.loadTimeline(channelId: feed.otherChannelId);
      expect(channels.windows.single.channel, feed.otherChannelId);
      expect(channels.intents, isEmpty);
      expect(third.timelineRecommended, isFalse);
      expect(third.timelineItems.single.postId, _id(9));

      final latest = _Api()
        ..recommendation = _available()
        ..round = _round([1], receipt: 'receipt_1');
      final fourth = _controller(latest, _Session());
      await fourth.loadTimeline(recommended: false);
      expect(latest.intents, isEmpty);
      expect(fourth.timelineRecommended, isFalse);
    },
  );

  test('an ended round keeps delivered rows and stops paging', () async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1], next: 'cursor_2', receipt: 'receipt_1')
      ..pageFailure = const PostFailure(
        kind: PostFailureKind.rejected,
        statusCode: 409,
        code: 'RECOMMENDATION_EXPIRED',
      );
    final controller = _controller(api, _Session());
    await controller.loadTimeline(recommended: true);

    await controller.loadTimeline(more: true);

    expect(api.pageCursors, ['cursor_2']);
    expect(controller.timelineRecommended, isTrue);
    expect(controller.timelineItems.map((p) => p.postId), [_id(1)]);
    expect(controller.timelineCursor, isNull);
    expect(controller.timelineError, isNull);
  });

  testWidgets('the home feed reports a card only after the frame shows it', (
    tester,
  ) async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1], receipt: 'receipt_1');
    final fixture = feed.FeedFixture(await IdentityTestFixture.create(), api);
    addTearDown(fixture.dispose);

    await tester.pumpWidget(feed.screen(fixture));
    await tester.pumpAndSettle();

    expect(api.intents, hasLength(1));
    expect(fixture.controller.homeFeed.timelineRecommended, isTrue);
    expect(api.feedback.single.receipt, 'receipt_1');
    expect(api.feedback.single.postIds, [_id(1)]);
  });

  testWidgets('cards below the fold are reported only after scrolling', (
    tester,
  ) async {
    final api = _Api()
      ..recommendation = _available()
      ..round = _round([1, 2, 3, 4, 5, 6], receipt: 'receipt_1');
    final fixture = feed.FeedFixture(await IdentityTestFixture.create(), api);
    addTearDown(fixture.dispose);

    await tester.pumpWidget(feed.screen(fixture));
    await tester.pumpAndSettle();

    final first = api.feedback.expand((batch) => batch.postIds).toSet();
    expect(first, isNotEmpty);
    expect(first, isNot(contains(_id(6))));

    await tester.drag(
      find.byKey(const ValueKey('production-feed')),
      const Offset(0, -4000),
    );
    await tester.pumpAndSettle();

    final all = api.feedback.expand((batch) => batch.postIds).toSet();
    expect(all, contains(_id(6)));
  });
}
