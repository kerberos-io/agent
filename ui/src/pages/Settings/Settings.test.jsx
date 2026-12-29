/* eslint-env jest */
import { vi } from 'vitest';
/* eslint-disable react/prop-types */
import React from 'react';
import { render } from '@testing-library/react';
import { Settings } from './Settings';
import agentReducer from '../../reducers/agent';

const imageCanvasProps = [];

vi.mock('rxjs', () => ({
  interval: vi.fn(() => ({
    subscribe: vi.fn(() => ({
      unsubscribe: vi.fn(),
    })),
  })),
}));

vi.mock('@kerberos-io/ui', () => {
  const Mock = ({ children }) => <div>{children}</div>;
  return {
    Breadcrumb: Mock,
    ControlBar: Mock,
    Input: Mock,
    Button: Mock,
    Block: Mock,
    BlockHeader: Mock,
    BlockBody: Mock,
    BlockFooter: Mock,
    InfoBar: Mock,
    Dropdown: Mock,
    Tabs: Mock,
    Tab: Mock,
    Icon: Mock,
    Toggle: Mock,
  };
});

vi.mock('react-redux', () => ({
  connect: () => (Component) => Component,
}));
vi.mock('react-i18next', () => ({
  withTranslation: () => (Component) => Component,
}));
vi.mock('react-router-dom', () => ({
  Link: ({ children }) => <>{children}</>,
  withRouter: (Component) => Component,
}));
vi.mock('@giantmachines/redux-websocket', () => ({
  send: vi.fn(),
}));
vi.mock('../../components/ImageCanvas/ImageCanvas', () => ({
  default: (props) => {
    imageCanvasProps.push(props);
    return null;
  },
}));
vi.mock('../../websocket', () => ({
  default: 'uuid-1',
}));
vi.mock('../../actions/agent', () => ({
  addRegion: vi.fn(),
  updateRegion: vi.fn(),
  removeRegion: vi.fn(),
  saveConfig: vi.fn(),
  verifyOnvif: vi.fn(),
  verifyCamera: vi.fn(),
  verifyHub: vi.fn(),
  verifyPersistence: vi.fn(),
  verifySecondaryPersistence: vi.fn(),
  getConfig: vi.fn(),
  updateConfig: vi.fn(),
}));

describe('Settings liveview lifecycle', () => {
  const config = {
    config: {
      offline: 'false',
      region: {
        polygon: [],
      },
    },
  };

  const baseProps = () => ({
    t: (value) => value,
    connected: true,
    config,
    images: [],
    dispatchVerifyHub: vi.fn(),
    dispatchVerifyPersistence: vi.fn(),
    dispatchVerifySecondaryPersistence: vi.fn(),
    dispatchGetConfig: vi.fn(),
    dispatchUpdateConfig: vi.fn(),
    dispatchSaveConfig: vi.fn(),
    dispatchAddRegion: vi.fn(),
    dispatchUpdateRegion: vi.fn(),
    dispatchRemoveRegion: vi.fn(),
    dispatchVerifyCamera: vi.fn(),
    dispatchVerifyOnvif: vi.fn(),
    dispatchSend: vi.fn(),
  });

  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('starts and stops SD imagery with the conditions editor visibility', () => {
    const props = baseProps();
    const settings = new Settings(props);
    settings.props = props;
    settings.state = {
      ...settings.state,
      selectedTab: 'conditions',
      search: '',
    };
    settings.initialiseLiveview = vi.fn();
    settings.stopLiveview = vi.fn();

    settings.componentDidUpdate(props, {
      ...settings.state,
      selectedTab: 'overview',
      search: '',
    });
    expect(settings.initialiseLiveview).toHaveBeenCalledTimes(1);

    settings.initialiseLiveview.mockClear();
    settings.state = {
      ...settings.state,
      selectedTab: 'overview',
    };
    settings.componentDidUpdate(props, {
      ...settings.state,
      selectedTab: 'conditions',
      search: '',
    });
    expect(settings.stopLiveview).toHaveBeenCalledTimes(1);
  });

  it('re-requests SD imagery after reconnect when the editor is active', () => {
    const props = baseProps();
    const settings = new Settings(props);
    settings.props = props;
    settings.state = {
      ...settings.state,
      selectedTab: 'conditions',
      search: '',
    };
    settings.sdLiveviewActive = true;
    settings.requestSDLiveviewFrame = vi.fn();

    settings.componentDidUpdate(
      {
        ...props,
        connected: false,
      },
      settings.state
    );

    expect(settings.requestSDLiveviewFrame).toHaveBeenCalledTimes(1);
  });

  it('stops the SD imagery subscription on unmount', () => {
    const props = baseProps();
    const settings = new Settings(props);
    settings.props = props;
    settings.sdLiveviewActive = true;
    settings.requestStreamSubscription = {
      unsubscribe: vi.fn(),
    };

    settings.componentWillUnmount();

    expect(settings.requestStreamSubscription).toBeNull();
    expect(props.dispatchSend).toHaveBeenCalledWith({
      client_id: 'uuid-1',
      message_type: 'stop-sd',
    });
  });
});

describe('Settings persistence', () => {
  it('edits the S3-compatible storage settings under config.s3compatible', () => {
    const findElements = (node, predicate, found = []) => {
      if (Array.isArray(node)) {
        node.forEach((child) => findElements(child, predicate, found));
      } else if (node && typeof node === 'object' && node.props) {
        if (predicate(node)) {
          found.push(node);
        }
        findElements(node.props.children, predicate, found);
      }
      return found;
    };
    const props = {
      t: (value) => value,
      config: {
        config: {
          offline: 'false',
          region: {
            polygon: [],
          },
          cloud: 's3compatible',
          s3compatible: { endpoint: 'https://s3.example.com:9000' },
        },
      },
      dispatchUpdateConfig: vi.fn(),
    };
    const settings = new Settings(props);
    settings.props = props;
    settings.state = {
      ...settings.state,
      selectedTab: 'persistence',
    };

    expect(settings.storageTypes).toContainEqual({
      label: 'S3-compatible storage',
      value: 's3compatible',
    });
    const isS3CompatibleField = (element) =>
      typeof element.props.label === 'string' &&
      element.props.label.startsWith('settings.persistence.s3compatible_');
    const fields = findElements(settings.render(), isS3CompatibleField);
    expect(fields.map((field) => field.props.label)).toEqual([
      'settings.persistence.s3compatible_endpoint',
      'settings.persistence.s3compatible_region',
      'settings.persistence.s3compatible_bucket',
      'settings.persistence.s3compatible_directory',
      'settings.persistence.s3compatible_addressingstyle',
      'settings.persistence.s3compatible_accesskey',
      'settings.persistence.s3compatible_secretkey',
    ]);
    expect(fields[0].props.value).toBe('https://s3.example.com:9000');

    const block = 's3compatible';
    const addressingStyle = fields[4];
    expect(addressingStyle.props.items.map((item) => item.value)).toEqual([
      'auto',
      'path',
      'virtual',
    ]);
    expect(addressingStyle.props.selected).toEqual(['auto']);
    addressingStyle.props.onChange(['path']);
    expect(props.dispatchUpdateConfig).toHaveBeenLastCalledWith(block, {
      endpoint: 'https://s3.example.com:9000',
      addressing_style: 'path',
    });

    const inputs = fields.filter((field) => field !== addressingStyle);
    const keys = [
      'endpoint',
      'region',
      'bucket',
      'directory',
      'access_key',
      'secret_key',
    ];
    inputs.forEach((input, index) => {
      input.props.onChange({ target: { value: `value-${index}` } });
      expect(props.dispatchUpdateConfig).toHaveBeenLastCalledWith(block, {
        endpoint: 'https://s3.example.com:9000',
        [keys[index]]: `value-${index}`,
      });
    });
  });
});

describe('Settings region editor', () => {
  const renderConditions = (region) => {
    const props = {
      t: (value) => value,
      connected: true,
      config: { config: { offline: 'false', region } },
      images: ['snapshot'],
      dispatchVerifyHub: vi.fn(),
      dispatchVerifyPersistence: vi.fn(),
      dispatchVerifySecondaryPersistence: vi.fn(),
      dispatchGetConfig: vi.fn(),
      dispatchUpdateConfig: vi.fn(),
      dispatchSaveConfig: vi.fn(),
      dispatchAddRegion: vi.fn(),
      dispatchUpdateRegion: vi.fn(),
      dispatchRemoveRegion: vi.fn(),
      dispatchVerifyCamera: vi.fn(),
      dispatchVerifyOnvif: vi.fn(),
      dispatchSend: vi.fn(),
    };
    const settings = new Settings(props);
    settings.props = props;
    settings.state = {
      ...settings.state,
      selectedTab: 'conditions',
      search: '',
    };
    imageCanvasProps.length = 0;
    render(settings.render());
    return imageCanvasProps[imageCanvasProps.length - 1];
  };

  it('passes the coordinate space of a normalized region to the editor', () => {
    const polygon = [
      {
        id: '1',
        coordinates: [
          { x: 0.1, y: 0.1 },
          { x: 0.9, y: 0.1 },
          { x: 0.5, y: 0.9 },
        ],
      },
    ];
    const canvas = renderConditions({
      coordinate_space: 'normalized',
      polygon,
    });
    expect(canvas).toBeDefined();
    expect(canvas.coordinateSpace).toBe('normalized');
    expect(canvas.polygons).toBe(polygon);
  });

  it('passes no coordinate space for a legacy region', () => {
    const canvas = renderConditions({ polygon: [] });
    expect(canvas).toBeDefined();
    expect(canvas.coordinateSpace).toBeUndefined();
  });
});

describe('agent reducer region editing', () => {
  const state = (region) => ({
    config: { config: { offline: 'false', region } },
  });
  const normalizedPoints = [
    { x: 0.1, y: 0.1 },
    { x: 0.9, y: 0.1 },
    { x: 0.5, y: 0.9 },
  ];

  it('keeps coordinate_space when regions are added, updated and removed', () => {
    let next = agentReducer(
      state({ coordinate_space: 'normalized', polygon: [] }),
      { type: 'ADD_REGION', id: '1', polygon: { points: normalizedPoints } }
    );
    expect(next.config.config.region).toEqual({
      coordinate_space: 'normalized',
      polygon: [{ id: '1', coordinates: normalizedPoints }],
    });

    const moved = [
      { x: 0.2, y: 0.2 },
      { x: 0.8, y: 0.2 },
      { x: 0.5, y: 0.8 },
    ];
    next = agentReducer(next, {
      type: 'UPDATE_REGION',
      id: '1',
      polygon: { points: moved },
    });
    expect(next.config.config.region).toEqual({
      coordinate_space: 'normalized',
      polygon: [{ id: '1', coordinates: moved }],
    });

    next = agentReducer(next, { type: 'REMOVE_REGION', id: '1' });
    expect(next.config.config.region).toEqual({
      coordinate_space: 'normalized',
      polygon: [],
    });
  });

  it('keeps a legacy region legacy', () => {
    const next = agentReducer(state({ polygon: [] }), {
      type: 'ADD_REGION',
      id: '1',
      polygon: { points: [{ x: 64, y: 36 }] },
    });
    expect(next.config.config.region).toEqual({
      polygon: [{ id: '1', coordinates: [{ x: 64, y: 36 }] }],
    });
  });
});

describe('Settings from environment variables', () => {
  const managed = (envManaged, path) => {
    const settings = new Settings();
    settings.props = { config: { config: {}, env_managed: envManaged } };
    return settings.isEnvManaged(path);
  };

  it('locks the settings that environment variables set', () => {
    const paths = { all: false, paths: ['moq_url'] };
    expect(managed(paths, 'moq_url')).toBe(true);
    expect(managed(paths, 'moq_enabled')).toBe(false);
    expect(managed({ all: true, paths: [] }, 'moq_enabled')).toBe(true);
    expect(managed(undefined, 'moq_enabled')).toBe(false);
  });

  it('finds the streaming section by its technologies', () => {
    const settings = new Settings();
    const sections = (search) =>
      settings.getVisibleSections(
        {},
        {
          selectedTab: 'all',
          search,
        }
      );
    expect(sections('moq').showStreamingSection).toBe(true);
    expect(sections('turn').showStreamingSection).toBe(true);
    expect(sections('dropbox').showStreamingSection).toBe(false);
  });
});
