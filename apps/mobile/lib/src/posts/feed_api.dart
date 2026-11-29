import 'dart:math';

import '../channels/channel.dart';
import 'post_api.dart';
import 'post_models.dart';
import 'post_interactions_api.dart';
import 'post_media_api.dart';
import 'post_protocol.dart';
import 'post_tags.dart';

/// New public feed projection; legacy PostCard/Detail remain strict and unchanged.
class FeedPost extends PostCard {
  const FeedPost({
    required super.postId,
    required super.channelId,
    required super.title,
    required super.author,
    required super.publishedAt,
    super.tags,
    required this.body,
    required this.viewCount,
    this.imageCount = 0,
    this.imageSizes,
  });
  final String body;
  final int viewCount, imageCount;
  final List<({int width, int height})>? imageSizes;
  static FeedPost fromJson(Object? raw) {
    final m = PostJson.record(
      raw,
      {
        'postId',
        'channelId',
        'title',
        'body',
        'author',
        'publishedAt',
        'viewCount',
      },
      optional: {'imageCount', 'imageSizes', 'tags'},
    );
    final title = PostJson.text(m, 'title', maxLength: 4096);
    final imageCount = PostJson.imageCount(m);
    List<({int width, int height})>? sizes;
    if (m.containsKey('imageSizes')) {
      final rawSizes = m['imageSizes'];
      if (rawSizes is! List || rawSizes.length != imageCount) {
        throw const FormatException('Mismatched feed image geometry');
      }
      sizes = List.unmodifiable(
        rawSizes.map((raw) {
          final size = PostJson.record(raw, {'width', 'height'});
          final width = PostJson.integer(size, 'width', 1, 16384);
          final height = PostJson.integer(size, 'height', 1, 16384);
          if (width * height > 12 * 1024 * 1024) {
            throw const FormatException('Invalid feed image geometry');
          }
          return (width: width, height: height);
        }),
      );
    }
    final body = PostJson.text(
      m,
      'body',
      maxLength: 65536,
      allowEmpty: imageCount > 0,
    );
    PostContentRules.validateTitle(title);
    if (body.isNotEmpty || imageCount == 0) {
      PostContentRules.validateBody(body);
    }
    return FeedPost(
      postId: PostJson.id(m, 'postId'),
      channelId: PostJson.id(m, 'channelId'),
      title: title,
      body: body,
      author: PostAuthor.fromJson(m['author']),
      publishedAt: PostJson.date(m, 'publishedAt'),
      viewCount: PostJson.integer(m, 'viewCount', 0, 9223372036854775807),
      imageCount: imageCount,
      imageSizes: sizes,
      tags: PostTags.read(m),
    );
  }
}

class FeedPreferences {
  FeedPreferences(Iterable<String> ids)
    : blockedChannelIds = Set.unmodifiable(ids) {
    if (blockedChannelIds.length > ChannelDirectory.catalogCodes.length) {
      throw const FormatException('Too many channels');
    }
    for (final id in blockedChannelIds) {
      PostProtocol.resourceId(id);
    }
  }
  final Set<String> blockedChannelIds;
  static FeedPreferences fromJson(Object? raw) {
    final m = PostJson.record(raw, {'blockedChannelIds'});
    final ids = m['blockedChannelIds'];
    if (ids is! List ||
        ids.any((id) => id is! String) ||
        ids.toSet().length != ids.length) {
      throw const FormatException('Invalid feed preferences');
    }
    return FeedPreferences(ids.cast<String>());
  }
}

class PostViews {
  const PostViews(this.postId, this.viewCount);
  final String postId;
  final int viewCount;
  static PostViews fromJson(Object? raw) {
    final m = PostJson.record(raw, {'postId', 'viewCount'});
    return PostViews(
      PostJson.id(m, 'postId'),
      PostJson.integer(m, 'viewCount', 0, 9223372036854775807),
    );
  }
}

/// A public author header plus that identity's published posts. The source
/// post anchors the author; the payload never carries an identity selector.
class AuthorProfile {
  AuthorProfile({
    required this.author,
    required List<FeedPost> items,
    required this.nextCursor,
  }) : items = List.unmodifiable(items);
  final PostAuthor author;
  final List<FeedPost> items;
  final String? nextCursor;
  static AuthorProfile fromJson(Object? raw) {
    final m = PostJson.record(raw, {'author', 'items', 'nextCursor'});
    final items = m['items'];
    if (items is! List ||
        items.length > 50 ||
        m['nextCursor'] != null && m['nextCursor'] is! String) {
      throw const FormatException('Invalid author profile');
    }
    final author = PostAuthor.fromJson(m['author']);
    final posts = items.map(FeedPost.fromJson).toList(growable: false);
    if (posts.map((post) => post.postId).toSet().length != posts.length ||
        posts.any((post) => !_sameAuthor(post.author, author))) {
      throw const FormatException('Invalid author profile posts');
    }
    return AuthorProfile(
      author: author,
      items: posts,
      nextCursor: PostProtocol.cursor(m['nextCursor'] as String?),
    );
  }

  static bool _sameAuthor(PostAuthor left, PostAuthor right) =>
      left.state == right.state &&
      left.avatar == right.avatar &&
      left.nickname == right.nickname &&
      left.shortCode == right.shortCode;
}

abstract interface class FeedApi {
  Future<PostResponse<PostsPage<FeedPost>>> timeline({
    required String sessionToken,
    String? channelId,
    String? cursor,
    int limit = 20,
  });
  Future<PostResponse<AuthorProfile>> authorProfile({
    required String sessionToken,
    required String postId,
    String? cursor,
    int limit = 20,
  });
  Future<PostResponse<FeedPreferences>> feedPreferences({
    required String sessionToken,
  });
  Future<PostResponse<FeedPreferences>> saveFeedPreferences({
    required String sessionToken,
    required Set<String> blockedChannelIds,
  });
  Future<PostResponse<PostViews>> registerPostView({
    required String sessionToken,
    required String postId,
  });
}

abstract interface class IncrementalFeedApi {
  Future<PostResponse<FeedWindow>> timelineWindow({
    required String sessionToken,
    String? channelId,
    String? cursor,
    String? refreshCursor,
  });
}

/// One caller-owned recommendation intent. The complete intent — nonce,
/// createdAt and context — is the server's idempotency identity, so a retry
/// after an unknown outcome must reuse the same instance. createdAt is the
/// trusted `Recommendation-Issued-At` text, never a local clock reading.
class RecommendationIntent {
  const RecommendationIntent({
    required this.nonce,
    required this.createdAt,
    required this.context,
  });

  RecommendationIntent.fresh({
    required this.createdAt,
    required this.context,
    Random? random,
  }) : nonce = _uuidV4(random ?? Random.secure());

  final String nonce, createdAt, context;

  Map<String, Object> toJson() => {
    'version': 1,
    'nonce': nonce,
    'createdAt': createdAt,
    'context': context,
  };

  static String _uuidV4(Random random) {
    final bytes = List<int>.generate(16, (_) => random.nextInt(256));
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    final hex = bytes
        .map((byte) => byte.toRadixString(16).padLeft(2, '0'))
        .join();
    return '${hex.substring(0, 8)}-${hex.substring(8, 12)}-'
        '${hex.substring(12, 16)}-${hex.substring(16, 20)}-'
        '${hex.substring(20)}';
  }
}

/// A committed recommendation page. `feedbackReceipt` is bound to this page's
/// delivered slots, so exposures must be reported against the receipt of the
/// page that delivered them.
class RecommendationPage {
  RecommendationPage({
    required List<FeedPost> items,
    required this.nextCursor,
    required this.feedbackReceipt,
    required this.expiresAt,
    required this.feedbackUntil,
  }) : items = List.unmodifiable(items);
  final List<FeedPost> items;
  final String? nextCursor, feedbackReceipt;
  final DateTime expiresAt, feedbackUntil;

  factory RecommendationPage.fromJson(Object? raw) {
    final m = PostJson.record(raw, {
      'version',
      'items',
      'nextCursor',
      'feedbackReceipt',
      'expiresAt',
      'feedbackUntil',
    });
    if (PostJson.integer(m, 'version', 1, 1) != 1) {
      throw const FormatException('Unsupported recommendation page');
    }
    final items = m['items'];
    if (items is! List || items.length > 10) {
      throw const FormatException('Invalid recommendation page');
    }
    final posts = items.map(FeedPost.fromJson).toList(growable: false);
    if (posts.map((post) => post.postId).toSet().length != posts.length) {
      throw const FormatException('Duplicate recommendation posts');
    }
    return RecommendationPage(
      items: posts,
      nextCursor: _token(m['nextCursor']),
      feedbackReceipt: _token(m['feedbackReceipt']),
      expiresAt: PostJson.date(m, 'expiresAt'),
      feedbackUntil: PostJson.date(m, 'feedbackUntil'),
    );
  }

  static String? _token(Object? value) {
    if (value == null) return null;
    if (value is! String ||
        value.isEmpty ||
        value.length > 1024 ||
        !RegExp(r'^[A-Za-z0-9_-]+$').hasMatch(value)) {
      throw const FormatException('Invalid recommendation token');
    }
    return value;
  }
}

class RecommendationAck {
  const RecommendationAck(this.accepted);
  final bool accepted;

  static RecommendationAck fromJson(Object? raw) {
    final m = PostJson.record(raw, {'accepted'});
    if (m['accepted'] != true) {
      throw const FormatException('Recommendation feedback not accepted');
    }
    return const RecommendationAck(true);
  }
}

abstract interface class RecommendationFeedApi {
  Future<PostResponse<RecommendationPage>> startRecommendationRound({
    required String sessionToken,
    required RecommendationIntent intent,
  });
  Future<PostResponse<RecommendationPage>> recommendationRoundPage({
    required String sessionToken,
    required String cursor,
  });
  Future<PostResponse<RecommendationAck>> recordRecommendationExposure({
    required String sessionToken,
    required String receipt,
    required List<String> postIds,
  });
}

class FeedWindow {
  FeedWindow({
    required List<FeedPost> items,
    this.previews,
    required this.nextCursor,
    required this.refreshCursor,
    required this.insertAfter,
  }) : items = List.unmodifiable(items);
  final List<FeedPost> items;
  final FeedPreviewPage? previews;
  final String? nextCursor, refreshCursor, insertAfter;

  factory FeedWindow.fromJson(Object? raw, {bool allowPreviews = false}) {
    final m = PostJson.record(
      raw,
      {'items', 'nextCursor', 'refreshCursor', 'insertAfter'},
      optional: {if (allowPreviews) 'previews'},
    );
    final items = m['items'];
    if (items is! List ||
        items.length > 10 ||
        m['nextCursor'] != null && m['nextCursor'] is! String ||
        m['refreshCursor'] != null && m['refreshCursor'] is! String ||
        m['insertAfter'] != null && m['insertAfter'] is! String) {
      throw const FormatException('Invalid incremental feed');
    }
    final posts = items.map(FeedPost.fromJson).toList();
    if (posts.map((p) => p.postId).toSet().length != posts.length) {
      throw const FormatException('Duplicate incremental posts');
    }
    return FeedWindow(
      items: posts,
      previews: m.containsKey('previews')
          ? FeedPreviewPage.fromJson(m['previews'], posts)
          : null,
      nextCursor: PostProtocol.cursor(m['nextCursor'] as String?),
      refreshCursor: PostProtocol.cursor(m['refreshCursor'] as String?),
      insertAfter: m['insertAfter'] == null
          ? null
          : PostProtocol.resourceId(m['insertAfter'] as String),
    );
  }
}

class FeedPreviewPage {
  const FeedPreviewPage(this.items, this.imageManifests);
  final List<PostInteractions> items;
  final Map<String, PostMediaManifest> imageManifests;

  factory FeedPreviewPage.fromJson(Object? raw, List<FeedPost> posts) {
    final data = PostJson.record(raw, {'items', 'imageManifests'});
    final items = data['items'];
    final manifests = data['imageManifests'];
    final imagePosts = posts
        .where((post) => post.imageCount > 0)
        .take(3)
        .toList();
    if (items is! List ||
        items.length != posts.length ||
        manifests is! List ||
        manifests.length != imagePosts.length) {
      throw const FormatException('Invalid feed previews');
    }
    final values = items.map(PostInteractions.fromJson).toList();
    for (var i = 0; i < values.length; i++) {
      if (values[i].postId != posts[i].postId) {
        throw const FormatException('Mismatched feed interactions');
      }
    }
    final images = <String, PostMediaManifest>{};
    for (var i = 0; i < manifests.length; i++) {
      final id = imagePosts[i].postId;
      final group = PostMediaManifest.fromJson(manifests[i], id);
      if (group.images.isEmpty ||
          group.images.any((image) => image.preview.exactLength)) {
        throw const FormatException('Invalid feed thumbnail manifest');
      }
      images[id] = group;
    }
    return FeedPreviewPage(values, images);
  }
}
