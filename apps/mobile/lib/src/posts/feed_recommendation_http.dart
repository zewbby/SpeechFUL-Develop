part of 'http_post_api.dart';

extension _RecommendationHttp on HttpPostApi {
  Future<PostResponse<RecommendationPage>> _startRecommendationRound({
    required String sessionToken,
    required RecommendationIntent intent,
  }) => _input(() {
    PostProtocol.resourceId(intent.nonce);
    PostJson.utc(intent.createdAt);
    if (!RegExp(r'^[A-Za-z0-9_-]{1,2048}$').hasMatch(intent.context)) {
      throw const FormatException('Invalid recommendation context');
    }
    return _send(
      sessionToken,
      'POST',
      '/api/v1/feed/recommendation/start',
      body: intent.toJson(),
      maxRequestBytes: 16384,
      decode: RecommendationPage.fromJson,
    );
  });

  Future<PostResponse<RecommendationPage>> _recommendationRoundPage({
    required String sessionToken,
    required String cursor,
  }) => _input(() {
    if (cursor.isEmpty ||
        cursor.length > 1024 ||
        !RegExp(r'^[A-Za-z0-9_-]+$').hasMatch(cursor)) {
      throw const FormatException('Invalid recommendation cursor');
    }
    return _send(
      sessionToken,
      'POST',
      '/api/v1/feed/recommendation/page',
      body: {'cursor': cursor},
      decode: RecommendationPage.fromJson,
    );
  });

  Future<PostResponse<RecommendationAck>> _recordRecommendationExposure({
    required String sessionToken,
    required String receipt,
    required List<String> postIds,
  }) => _input(() {
    if (receipt.isEmpty ||
        receipt.length > 1024 ||
        !RegExp(r'^[A-Za-z0-9_-]+$').hasMatch(receipt) ||
        postIds.length > 10 ||
        postIds.toSet().length != postIds.length) {
      throw const FormatException('Invalid recommendation feedback');
    }
    for (final id in postIds) {
      PostProtocol.resourceId(id);
    }
    return _send(
      sessionToken,
      'POST',
      '/api/v1/feed/recommendation/feedback',
      body: {'receipt': receipt, 'postIds': postIds},
      decode: RecommendationAck.fromJson,
    );
  });
}
