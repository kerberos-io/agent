/* eslint-env jest */
import { vi } from 'vitest';
import {
  ImageCanvas,
  fromSourcePixels,
  roundNormalized,
  toSourcePixels,
} from './ImageCanvas';

vi.mock('vott-ct', () => ({
  CanvasTools: {
    Editor: vi.fn(),
    Core: {
      RegionData: vi.fn(),
      Point2D: vi.fn(),
      Tag: vi.fn(),
      TagsDescriptor: vi.fn(),
      Colors: {
        Color: vi.fn(),
      },
    },
  },
}));

vi.mock('vott-ct/lib/js/CanvasTools/Interface/ISelectorSettings', () => ({
  SelectionMode: {
    NONE: 'none',
    RECT: 'rect',
    POLYGON: 'polygon',
  },
}));

vi.mock('vott-ct/lib/js/CanvasTools/Core/RegionData', () => ({
  RegionDataType: {
    Polygon: 'polygon',
  },
}));

describe('ImageCanvas update guards', () => {
  const callbacks = {
    onAddRegion: vi.fn(),
    onUpdateRegion: vi.fn(),
    onDeleteRegion: vi.fn(),
  };

  const baseProps = () => ({
    image: 'image-a',
    polygons: [],
    device: 'device-1',
    ...callbacks,
  });

  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('ignores unrelated parent updates', () => {
    const props = {
      ...baseProps(),
      unrelated: 'next',
    };
    const canvas = new ImageCanvas(props);
    canvas.props = props;
    canvas.loadImage = vi.fn();
    canvas.loadData = vi.fn();

    canvas.componentDidUpdate({
      ...props,
      unrelated: 'previous',
    });

    expect(canvas.loadImage).not.toHaveBeenCalled();
    expect(canvas.loadData).not.toHaveBeenCalled();
  });

  it('reloads the image only when the image source changes', () => {
    const props = baseProps();
    const canvas = new ImageCanvas(props);
    canvas.props = props;
    canvas.loadImage = vi.fn();
    canvas.loadData = vi.fn();

    canvas.componentDidUpdate({
      ...props,
      image: 'image-b',
    });

    expect(canvas.loadImage).toHaveBeenCalledTimes(1);
    expect(canvas.loadImage).toHaveBeenCalledWith(
      'image-a',
      expect.any(Function)
    );
  });

  it('re-renders editor data when polygon props change', () => {
    const props = {
      ...baseProps(),
      polygons: [{ id: '1', coordinates: [] }],
    };
    const canvas = new ImageCanvas(props);
    canvas.props = props;
    canvas.currentImage = {
      width: 100,
      height: 100,
    };
    canvas.loadImage = vi.fn();
    canvas.loadData = vi.fn();

    canvas.componentDidUpdate({
      ...props,
      polygons: [],
    });

    expect(canvas.loadImage).not.toHaveBeenCalled();
    expect(canvas.loadData).toHaveBeenCalledWith(canvas.currentImage);
  });

  it('re-renders editor data when the coordinate space changes', () => {
    const props = {
      ...baseProps(),
      coordinateSpace: 'normalized',
    };
    const canvas = new ImageCanvas(props);
    canvas.props = props;
    canvas.currentImage = { width: 100, height: 100 };
    canvas.loadImage = vi.fn();
    canvas.loadData = vi.fn();

    canvas.componentDidUpdate({
      ...props,
      coordinateSpace: undefined,
    });

    expect(canvas.loadData).toHaveBeenCalledWith(canvas.currentImage);
  });
});

describe('ImageCanvas coordinate space helpers', () => {
  it('rounds normalized values to 4 decimals and clamps them', () => {
    expect(roundNormalized(0.123456)).toBe(0.1235);
    expect(roundNormalized(1 / 3)).toBe(0.3333);
    expect(roundNormalized(-0.1)).toBe(0);
    expect(roundNormalized(1.2)).toBe(1);
    expect(roundNormalized(NaN)).toBe(0);
  });

  it('scales normalized coordinates to snapshot pixels', () => {
    const coordinates = [
      { x: 0.1, y: 0.25 },
      { x: 1, y: 1 },
    ];
    expect(toSourcePixels(coordinates, 'normalized', 640, 360)).toEqual([
      { x: 64, y: 90 },
      { x: 640, y: 360 },
    ]);
  });

  it('keeps legacy coordinates as snapshot pixels', () => {
    const coordinates = [{ x: 64, y: 90 }];
    expect(toSourcePixels(coordinates, undefined, 640, 360)).toBe(coordinates);
    expect(toSourcePixels(coordinates, '', 640, 360)).toBe(coordinates);
    expect(toSourcePixels(coordinates, 'pixels', 640, 360)).toBe(coordinates);
  });

  it('divides by the snapshot size when the region is normalized', () => {
    const region = {
      x: 64,
      y: 36,
      width: 512,
      height: 288,
      type: 'polygon',
      points: [
        { x: 64, y: 36 },
        { x: 576, y: 36 },
        { x: 700, y: 324 },
      ],
    };
    expect(fromSourcePixels(region, 'normalized', 640, 360)).toEqual({
      x: 0.1,
      y: 0.1,
      width: 0.8,
      height: 0.8,
      type: 'polygon',
      points: [
        { x: 0.1, y: 0.1 },
        { x: 0.9, y: 0.1 },
        { x: 1, y: 0.9 },
      ],
    });
    expect(fromSourcePixels(region, undefined, 640, 360)).toBe(region);
  });
});

describe('ImageCanvas region editing', () => {
  const sourceRegion = {
    x: 64,
    y: 36,
    width: 512,
    height: 288,
    type: 'polygon',
    points: [
      { x: 64, y: 36 },
      { x: 576, y: 36 },
      { x: 320, y: 324 },
    ],
  };

  const setup = async (coordinateSpace, polygons) => {
    const props = {
      image: 'image-a',
      polygons,
      coordinateSpace,
      device: 'device-1',
      onAddRegion: vi.fn(),
      onUpdateRegion: vi.fn(),
      onDeleteRegion: vi.fn(),
    };
    const canvas = new ImageCanvas(props);
    canvas.props = props;
    canvas.tranformPolygon = vi.fn((points) => ({ points }));
    canvas.generateRandomTagsDescriptor = vi.fn();
    canvas.editor = {
      addContentSource: vi.fn(() => Promise.resolve()),
      scaleRegionToFrameSize: vi.fn((region) => region),
      scaleRegionToSourceSize: vi.fn(() => sourceRegion),
      RM: {
        deleteAllRegions: vi.fn(),
        addRegion: vi.fn(),
      },
    };
    canvas.loadData({ width: 640, height: 360 });
    await Promise.resolve();
    return { canvas, props };
  };

  it('draws normalized regions in snapshot pixels and saves them normalized', async () => {
    const { canvas, props } = await setup('normalized', [
      {
        id: '1',
        coordinates: [
          { x: 0.1, y: 0.1 },
          { x: 0.9, y: 0.1 },
          { x: 0.5, y: 0.9 },
        ],
      },
    ]);

    expect(canvas.tranformPolygon).toHaveBeenCalledWith([
      { x: 64, y: 36 },
      { x: 576, y: 36 },
      { x: 320, y: 324 },
    ]);
    expect(canvas.editor.scaleRegionToFrameSize).toHaveBeenCalledWith(
      expect.anything(),
      640,
      360,
    );

    canvas.editor.onRegionMoveEnd('1', {});
    expect(canvas.editor.scaleRegionToSourceSize).toHaveBeenCalledWith(
      {},
      640,
      360
    );
    expect(props.onUpdateRegion).toHaveBeenCalledWith(
      'device-1',
      '1',
      expect.objectContaining({
        points: [
          { x: 0.1, y: 0.1 },
          { x: 0.9, y: 0.1 },
          { x: 0.5, y: 0.9 },
        ],
      }),
    );

    canvas.editor.onSelectionEnd({ x: 64, y: 36, width: 512, height: 288 });
    expect(props.onAddRegion).toHaveBeenCalledWith(
      'device-1',
      expect.any(String),
      expect.objectContaining({
        points: [
          { x: 0.1, y: 0.1 },
          { x: 0.9, y: 0.1 },
          { x: 0.5, y: 0.9 },
        ],
      })
    );

    canvas.editor.onRegionDelete('1', {});
    expect(props.onDeleteRegion).toHaveBeenCalledWith(
      'device-1',
      '1',
      expect.objectContaining({ x: 0.1, y: 0.1, width: 0.8, height: 0.8 }),
    );
  });

  it('keeps legacy regions in snapshot pixels', async () => {
    const coordinates = [
      { x: 64, y: 36 },
      { x: 576, y: 36 },
      { x: 320, y: 324 },
    ];
    const { canvas, props } = await setup(undefined, [
      { id: '1', coordinates },
    ]);

    expect(canvas.tranformPolygon).toHaveBeenCalledWith(coordinates);

    canvas.editor.onRegionMoveEnd('1', {});
    expect(props.onUpdateRegion).toHaveBeenCalledWith(
      'device-1',
      '1',
      sourceRegion,
    );
  });
});
